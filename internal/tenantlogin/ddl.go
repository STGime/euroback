package tenantlogin

// Per-tenant `<schema>_ddl` logins (step 6 of per-project SQL logins).
//
// `<schema>_ddl` (migration 000063) owns the tenant's application tables
// and is a member of nothing. Tenant migrations already connect as it,
// switching its login on and off around each run. With a persistent login
// (DDL_PERSISTENT_LOGIN=1) the worker keeps it loginable like `_func`, so
// platform SQL can run on short-lived direct connections as the project's
// own role, with no on/off race between concurrent requests.
//
// Password: hex(HMAC-SHA256(DDL_PASSWORD_SECRET, "ddlpw:"+schema)) — the
// same derivation tenant migrations use, so both paths share one login.
// The worker sets a SCRAM verifier (salt derived from the secret), never
// the plaintext.

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// DDLConnLimit is the per-tenant connection limit on `<schema>_ddl`. Its
// consumers are short-lived direct connections from the gateway (console and
// MCP SQL, schema changes, migrations); this also bounds what one tenant can
// hold if it learns its password. 8 (was 4) gives headroom for a parallel
// MCP agent / several console tabs on one project without hitting 53300
// "too many connections for role" (the runner also retries that briefly).
const DDLConnLimit = 8

// PersistentDDLLogin reports whether DDL_PERSISTENT_LOGIN is on. Off: the
// worker leaves `_ddl` alone and tenant migrations switch its login on and
// off per run (the original behaviour). Read by the worker and the gateway
// — set it on both.
func PersistentDDLLogin() bool { return os.Getenv("DDL_PERSISTENT_LOGIN") == "1" }

// DDLRole returns the per-tenant DDL role for a schema.
func DDLRole(schema string) string { return schema + "_ddl" }

// DDLPassword derives the login password for a tenant's DDL role. Must
// match query.MigrationExecutor's derivation.
func DDLPassword(secret []byte, schema string) string {
	return hex.EncodeToString(hmacSHA256(secret, "ddlpw:"+schema))
}

// DDLScramVerifier returns the SCRAM-SHA-256 verifier for DDLPassword.
func DDLScramVerifier(secret []byte, schema string) (string, error) {
	return scramVerifier(DDLPassword(secret, schema), hmacSHA256(secret, "ddlsalt:"+schema)[:16])
}

// EnsureDDLLogin makes a tenant's `_ddl` role loginable with its derived
// credentials (LOGIN, DDLConnLimit, verifier, settings reset, CONNECT) and
// keeps its access in its own schema: USAGE on public (name resolution of
// the RLS helpers), and the same table / sequence / function privileges
// the tenant's `_func` role has (plus REFERENCES on real tables, so DDL run
// as `_ddl` can add a FK to a migrator-owned system table) — including the
// platform-managed system tables, which `_ddl` can read and write (subject to
// their RLS) but not alter — except CredentialTables, on which it holds
// nothing. Runs as eurobase_migrator via adminPool.
func EnsureDDLLogin(ctx context.Context, adminPool *pgxpool.Pool, database string, secret []byte, schema string) error {
	if !schemaRe.MatchString(schema) {
		return fmt.Errorf("invalid tenant schema %q", schema)
	}
	verifier, err := DDLScramVerifier(secret, schema)
	if err != nil {
		return err
	}
	role := DDLRole(schema)
	return ensureLogin(ctx, adminPool, database, role, verifier, DDLConnLimit, true, func(ctx context.Context, tx pgx.Tx) error {
		return grantDDLAccess(ctx, tx, schema, role)
	})
}

func grantDDLAccess(ctx context.Context, tx pgx.Tx, schema, role string) error {
	r := pgx.Identifier{role}.Sanitize()
	if err := grantExtensionFingerprint(ctx, tx, role); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "GRANT USAGE ON SCHEMA public TO "+r); err != nil {
		return fmt.Errorf("grant %s public usage: %w", role, err)
	}
	// A GRANT on a Scaleway-owned object by a non-owner is a WARNING, not an
	// error: verify the one that matters for name resolution.
	var publicUsage bool
	if err := tx.QueryRow(ctx, "SELECT has_schema_privilege($1, 'public', 'USAGE')", role).Scan(&publicUsage); err != nil {
		return fmt.Errorf("verify public usage: %w", err)
	}
	if !publicUsage {
		return fmt.Errorf("role %s has no USAGE on schema public and eurobase_migrator could not grant it (needs USAGE … WITH GRANT OPTION from the bootstrap owner)", role)
	}

	// Per object, the same privileges provision_tenant gives `_func`:
	// tables DML, sequences USAGE + SELECT, functions EXECUTE — PLUS
	// REFERENCES on real tables (r/p), so a developer running DDL as `_ddl`
	// can add a FOREIGN KEY to a migrator-owned system table (e.g. the
	// canonical `user_id uuid REFERENCES users(id)` RLS pattern). REFERENCES
	// is a table privilege only; views/mat-views/foreign tables (v/m/f) get
	// DML but not REFERENCES (GRANT would be meaningless / can error). The
	// per-object priv string is computed in SQL so the GRANT keyword stays
	// TABLE for all relkinds. Only objects whose owner the migrator can act
	// for (a GRANT on anything else errors, e.g. legacy developer-owned
	// tables), and only where the role lacks a privilege, so a steady-state
	// pass rewrites nothing.
	rows, err := tx.Query(ctx, `
		SELECT 'TABLE', c.oid::regclass::text, pg_has_role(current_user, c.relowner, 'USAGE'),
		       CASE WHEN c.relkind IN ('r', 'p')
		            THEN 'SELECT, INSERT, UPDATE, DELETE, REFERENCES'
		            ELSE 'SELECT, INSERT, UPDATE, DELETE' END
		  FROM pg_class c
		 WHERE c.relnamespace = $1::regnamespace
		   AND c.relkind IN ('r', 'p', 'v', 'm', 'f')
		   AND c.relname <> ALL($3)
		   AND NOT (has_table_privilege($2, c.oid, 'SELECT') AND has_table_privilege($2, c.oid, 'INSERT')
		        AND has_table_privilege($2, c.oid, 'UPDATE') AND has_table_privilege($2, c.oid, 'DELETE')
		        AND (c.relkind NOT IN ('r', 'p') OR has_table_privilege($2, c.oid, 'REFERENCES')))
		UNION ALL
		SELECT 'SEQUENCE', c.oid::regclass::text, pg_has_role(current_user, c.relowner, 'USAGE'), 'USAGE, SELECT'
		  FROM pg_class c
		 WHERE c.relnamespace = $1::regnamespace AND c.relkind = 'S'
		   AND NOT (has_sequence_privilege($2, c.oid, 'USAGE') AND has_sequence_privilege($2, c.oid, 'SELECT'))
		UNION ALL
		SELECT 'ROUTINE', p.oid::regprocedure::text, pg_has_role(current_user, p.proowner, 'USAGE'), 'EXECUTE'
		  FROM pg_proc p
		 WHERE p.pronamespace = $1::regnamespace AND p.prokind IN ('f', 'p')
		   AND NOT has_function_privilege($2, p.oid, 'EXECUTE')`, schema, role, CredentialTables)
	if err != nil {
		return fmt.Errorf("list %s objects: %w", schema, err)
	}
	type object struct{ kind, name, priv string }
	var grantable []object
	skipped := 0
	for rows.Next() {
		var o object
		var canGrant bool
		if err := rows.Scan(&o.kind, &o.name, &canGrant, &o.priv); err != nil {
			rows.Close()
			return err
		}
		if canGrant {
			grantable = append(grantable, o)
		} else {
			skipped++
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, o := range grantable {
		// o.name is a regclass / regprocedure rendering: already quoted.
		if _, err := tx.Exec(ctx, fmt.Sprintf("GRANT %s ON %s %s TO %s", o.priv, o.kind, o.name, r)); err != nil {
			return fmt.Errorf("grant %s on %s: %w", role, o.name, err)
		}
	}
	if skipped > 0 {
		slog.Warn("tenantlogin: objects the DDL role can't be granted access to (owner outside eurobase_migrator's reach)",
			"schema", schema, "count", skipped)
	}

	// Future objects the migrator creates there (as provision_tenant does
	// for `_func`).
	sc := pgx.Identifier{schema}.Sanitize()
	for _, q := range []string{
		fmt.Sprintf("ALTER DEFAULT PRIVILEGES FOR ROLE eurobase_migrator IN SCHEMA %s GRANT SELECT, INSERT, UPDATE, DELETE, REFERENCES ON TABLES TO %s", sc, r),
		fmt.Sprintf("ALTER DEFAULT PRIVILEGES FOR ROLE eurobase_migrator IN SCHEMA %s GRANT USAGE, SELECT ON SEQUENCES TO %s", sc, r),
	} {
		if _, err := tx.Exec(ctx, q); err != nil {
			return fmt.Errorf("default privileges for %s: %w", role, err)
		}
	}
	// The default privileges above also cover a credential table the
	// migrator re-creates; take those (and any older grant) back.
	return revokeCredentialAccessInPass(ctx, tx, schema, role)
}

// revokeCredentialAccessInPass is RevokeCredentialAccess for the login
// keepers: it runs in a savepoint, and a failure is logged (and retried on
// the next pass) without undoing the login the pass just set, so a new
// project still gets a working login. The migration path calls
// RevokeCredentialAccess directly and refuses to run instead.
func revokeCredentialAccessInPass(ctx context.Context, tx pgx.Tx, schema, role string) error {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return fmt.Errorf("savepoint: %w", err)
	}
	if err := RevokeCredentialAccess(ctx, sp, schema, role); err != nil {
		_ = sp.Rollback(ctx)
		slog.Error("tenantlogin: could not remove credential-table access", "schema", schema, "role", role, "error", err)
		return nil
	}
	return sp.Commit(ctx)
}

// CredentialTables are the system tables that hold credentials and
// secrets. The per-project roles that run developer-written SQL (`_ddl`:
// editor, transactions, data API, migrations; `_func`: functions, cron)
// get no privilege on them (migration 000147 for `_func`): the platform
// reads and writes them on its own pools.
var CredentialTables = []string{"refresh_tokens", "email_tokens", "vault_secrets"}

// credentialPrivQuery lists the credential tables in a schema that role
// can reach: any table privilege, any column privilege, or ownership (an
// owner keeps its rights after REVOKE, so it is listed as such).
const credentialPrivQuery = `
	SELECT c.oid::regclass::text, pg_has_role($2, c.relowner, 'USAGE')
	  FROM pg_class c
	 WHERE c.relnamespace = $1::regnamespace
	   AND c.relname = ANY($3)
	   AND (pg_has_role($2, c.relowner, 'USAGE')
	     OR has_table_privilege($2, c.oid, 'SELECT') OR has_table_privilege($2, c.oid, 'INSERT')
	     OR has_table_privilege($2, c.oid, 'UPDATE') OR has_table_privilege($2, c.oid, 'DELETE')
	     OR has_table_privilege($2, c.oid, 'TRUNCATE') OR has_table_privilege($2, c.oid, 'REFERENCES')
	     OR has_table_privilege($2, c.oid, 'TRIGGER')
	     OR has_any_column_privilege($2, c.oid, 'SELECT, INSERT, UPDATE, REFERENCES'))`

type credentialAccess struct {
	table string // regclass rendering: already quoted
	owned bool
}

// RevokeCredentialAccess removes every privilege role holds on the
// schema's credential tables (a table-level REVOKE ALL also clears column
// grants) and verifies none is left. A table role owns is an error: REVOKE can't take an owner's
// rights. Runs as eurobase_migrator; a steady-state call changes nothing.
func RevokeCredentialAccess(ctx context.Context, tx pgx.Tx, schema, role string) error {
	held, err := credentialTablesHeld(ctx, tx, schema, role)
	if err != nil {
		return err
	}
	if len(held) == 0 {
		return nil
	}
	r := pgx.Identifier{role}.Sanitize()
	for _, h := range held {
		if h.owned {
			return fmt.Errorf("role %s owns credential table %s (should be eurobase_migrator)", role, h.table)
		}
		if _, err := tx.Exec(ctx, fmt.Sprintf("REVOKE ALL ON TABLE %s FROM %s", h.table, r)); err != nil {
			return fmt.Errorf("revoke %s on %s: %w", role, h.table, err)
		}
	}
	// A REVOKE by a role that can't act for the grantor is a WARNING, not
	// an error: verify.
	left, err := credentialTablesHeld(ctx, tx, schema, role)
	if err != nil {
		return err
	}
	if len(left) > 0 {
		return fmt.Errorf("role %s still has privileges on %d credential table(s) after REVOKE (first: %s)", role, len(left), left[0].table)
	}
	return nil
}

func credentialTablesHeld(ctx context.Context, tx pgx.Tx, schema, role string) ([]credentialAccess, error) {
	rows, err := tx.Query(ctx, credentialPrivQuery, schema, role, CredentialTables)
	if err != nil {
		return nil, fmt.Errorf("list %s credential-table privileges: %w", role, err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (credentialAccess, error) {
		var a credentialAccess
		err := row.Scan(&a.table, &a.owned)
		return a, err
	})
}

// DDLEnsurer keeps every shared-cluster tenant's `_ddl` role loginable.
// Team projects keep running platform SQL as their dedicated instance's
// owner, so there is nothing to do there.
type DDLEnsurer struct {
	adminPool *pgxpool.Pool
	database  string
	secret    []byte

	mu       sync.Mutex
	ensured  map[string]bool
	lastFull time.Time
}

// NewDDLEnsurer returns nil when the secret is empty (tenant migrations
// are off too). A non-empty secret shorter than MinSecretLen is an error.
func NewDDLEnsurer(adminPool *pgxpool.Pool, database string, secret []byte) (*DDLEnsurer, error) {
	if len(secret) == 0 {
		return nil, nil
	}
	if len(secret) < MinSecretLen {
		return nil, fmt.Errorf("DDL_PASSWORD_SECRET too short: %d bytes, need at least %d", len(secret), MinSecretLen)
	}
	if adminPool == nil || database == "" {
		return nil, errors.New("tenantlogin: admin pool and database name are required")
	}
	return &DDLEnsurer{adminPool: adminPool, database: database, secret: secret, ensured: map[string]bool{}}, nil
}

// EnsureOne applies EnsureDDLLogin to one tenant.
func (e *DDLEnsurer) EnsureOne(ctx context.Context, schema string) error {
	if moved, err := SchemaMoved(ctx, e.adminPool, schema); err != nil {
		return err
	} else if moved {
		return ErrSchemaMoved
	}
	return EnsureDDLLogin(ctx, e.adminPool, e.database, e.secret, schema)
}

// EnsureAll applies EnsureOne to shared-cluster tenant schemas: new ones
// between full passes, every one at least once per FullPassInterval (which
// also undoes a password a tenant set on its own role).
func (e *DDLEnsurer) EnsureAll(ctx context.Context) (int, error) {
	// Each role's live state too: a login switched off (e.g. by a gateway
	// running without the flag) or a changed limit is repaired on this
	// pass, not only at the next full one.
	rows, err := e.adminPool.Query(ctx,
		`SELECT n.nspname, COALESCE(r.rolcanlogin AND r.rolconnlimit = $1, false)
		   FROM pg_namespace n
		   LEFT JOIN pg_roles r ON r.rolname = n.nspname || '_ddl'
		  WHERE n.nspname ~ '^tenant_[0-9a-f_]+$'`+notMovedSQL+`
		  ORDER BY 1`, DDLConnLimit)
	if err != nil {
		return 0, fmt.Errorf("list tenant schemas: %w", err)
	}
	type state struct {
		schema string
		ok     bool
	}
	var schemas []state
	for rows.Next() {
		var st state
		if err := rows.Scan(&st.schema, &st.ok); err != nil {
			rows.Close()
			return 0, fmt.Errorf("scan tenant schemas: %w", err)
		}
		schemas = append(schemas, st)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	e.mu.Lock()
	if time.Since(e.lastFull) >= FullPassInterval {
		e.ensured = map[string]bool{}
		e.lastFull = time.Now()
	}
	e.mu.Unlock()

	var firstErr error
	done := 0
	for _, st := range schemas {
		e.mu.Lock()
		skip := e.ensured[st.schema] && st.ok
		e.mu.Unlock()
		if skip {
			continue
		}
		if err := e.EnsureOne(ctx, st.schema); err != nil {
			slog.Error("tenantlogin: ensure DDL role login failed", "schema", st.schema, "error", err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		e.mu.Lock()
		e.ensured[st.schema] = true
		e.mu.Unlock()
		done++
	}
	return done, firstErr
}

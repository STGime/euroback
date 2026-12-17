package query

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// runDDL executes fn inside a fresh transaction with eurobase_migrator role
// elevation applied (when DeveloperRoleFromContext is set on ctx). Every
// mutating DDL helper in this file routes through here so all tenant DDL
// — whether triggered by the SDK or the platform/MCP path — runs as
// migrator and produces uniformly migrator-owned objects.
//
// Without this, SDK DDL ran as eurobase_gateway (gateway-owned tables) and
// MCP DDL ran as eurobase_developer (developer-owned tables). Cross-tool
// ALTER/DROP failed with "must be owner" and gateway-pool introspection
// queries returned empty column lists for developer-owned tables. See
// issues #40, #41, #42.
//
// Team-tier routing (PR-D): if the middleware has stashed a
// dedicated-instance pool on ctx (see ContextWithTenantPool),
// runDDL prefers it and skips the SET LOCAL ROLE eurobase_migrator
// (the dedicated instance has no eurobase_migrator role — the pool
// already connects as eurobase_owner via poolCache.GetOwner).
//
// Free/Pro / any request without the stashed pool: falls back to
// the shared `pool` argument, exactly the pre-PR-D behaviour.
func runDDL(ctx context.Context, pool *pgxpool.Pool, schemaName string, fn func(tx pgx.Tx) error) error {
	routed := TenantPoolFromContext(ctx) != nil

	// Step 6d: on the shared cluster, run console/MCP schema DDL as the
	// tenant's own `<schema>_ddl` login instead of SET LOCAL ROLE
	// eurobase_migrator, when the runner is configured (PLATFORM_DDL_LOGIN).
	// Not for dedicated (Team) traffic — that keeps the owner pool.
	if ddl := DDLLoginFromContext(ctx); ddl != nil && DeveloperRoleFromContext(ctx) && !routed {
		setup := func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "SET LOCAL search_path TO "+TenantSearchPath(schemaName, true)); err != nil {
				return fmt.Errorf("set search_path: %w", err)
			}
			return applyRLSContextTx(ctx, tx)
		}
		return ddl.Run(ctx, schemaName, false, setup, func(ctx context.Context, tx pgx.Tx) error {
			return withOwnerRightsGuard(ctx, tx, schemaName, func() error { return fn(tx) })
		})
	}

	pool, err := tenantDDLPool(ctx, pool)
	if err != nil {
		return err
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	if err := applyDeveloperRole(ctx, tx, routed); err != nil {
		return err
	}
	if err := withOwnerRightsGuard(ctx, tx, schemaName, func() error { return fn(tx) }); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// platformHelperFunctions are the per-tenant RLS helpers provision_tenant
// / dedicated_bootstrap.sql create in the tenant schema. Hidden from the
// function listing (readable by name, marked Platform) and refused by
// CreateFunction / DropFunction — CREATE OR REPLACE would silently
// rewrite RLS.
var platformHelperFunctions = map[string]bool{"auth_uid": true, "auth_role": true, "auth_email": true}

// validIdentRe matches safe SQL identifiers (letters, digits, underscores).
var validIdentRe = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// reservedTableNames are system tables that cannot be dropped or altered.
var reservedTableNames = map[string]bool{
	"storage_objects":          true,
	"storage_shared_prefixes":  true, // #697: the sharing API and storage policies depend on it
	"user_passkey_credentials": true, // #630: end-user passkeys
	"webauthn_challenges":      true,
	"users":                    true,
	"user_identities":          true,
	"refresh_tokens":           true,
	"email_tokens":             true,
	"vault_secrets":            true,
}

// ErrSystemTable: a request to change a platform-managed table — its RLS,
// policies, columns, constraints, indexes or triggers — or to create, drop
// or rename one (403).
var ErrSystemTable = errors.New("platform-managed table")

// refuseSystemTableRLS refuses RLS and policy changes on the platform's
// own tenant tables (tenantSystemTables). Their policies come from
// provision_tenant and the platform's code depends on them; on Team
// projects platform SQL runs as the database owner, so the database
// alone wouldn't stop it.
func refuseSystemTableRLS(tableName string) error {
	if !slices.Contains(tenantSystemTables, tableName) {
		return nil
	}
	return &RefusedError{Err: fmt.Errorf("%w: RLS and policies on %q are managed by the platform and can't be changed", ErrSystemTable, tableName)}
}

// refuseSystemTableChange refuses any schema change (columns,
// constraints, indexes, triggers, RLS) to a platform-managed table.
func refuseSystemTableChange(tableName string) error {
	if !reservedTableNames[tableName] {
		return nil
	}
	return &RefusedError{Err: fmt.Errorf("%w: %q is managed by the platform and can't be changed", ErrSystemTable, tableName)}
}

// ForeignKeyDefinition describes a foreign key to add.
type ForeignKeyDefinition struct {
	Column           string `json:"column"`
	ReferencedTable  string `json:"referenced_table"`
	ReferencedColumn string `json:"referenced_column"`
	OnDelete         string `json:"on_delete,omitempty"` // CASCADE, SET NULL, RESTRICT, NO ACTION (default)
}

// ColumnDefinition describes a column to create.
type ColumnDefinition struct {
	Name         string                `json:"name"`
	Type         string                `json:"type"`
	Nullable     bool                  `json:"nullable"`
	DefaultValue string                `json:"default_value,omitempty"`
	IsPrimaryKey bool                  `json:"is_primary_key"`
	IsUnique     bool                  `json:"is_unique,omitempty"`
	ForeignKey   *ForeignKeyDefinition `json:"foreign_key,omitempty"`
}

// UnmarshalJSON accepts the client-friendly aliases `primary_key` and
// `unique` in addition to the canonical `is_primary_key` / `is_unique`.
//
// The SDK (sdk/js) and CLI historically sent `primary_key` (and never had
// a unique flag at all), while the server and console used
// `is_primary_key` / `is_unique`. Go's non-strict decoder silently dropped
// the unrecognised fields, so SDK/CLI-created tables came out with NO
// primary key or unique constraint — a duplicate "PK" insert then returned
// 201 and stacked rows. Accepting both spellings fixes every already-
// deployed SDK/CLI client the moment the gateway ships, with no client
// upgrade required. When both an alias and its canonical field are present,
// either being true wins (OR), so a client can set a flag under whichever
// name it knows.
func (c *ColumnDefinition) UnmarshalJSON(data []byte) error {
	// alias prevents infinite recursion (it has no UnmarshalJSON method)
	// while keeping every canonical json tag.
	type alias ColumnDefinition
	var raw struct {
		alias
		PrimaryKeyAlias *bool `json:"primary_key"`
		UniqueAlias     *bool `json:"unique"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*c = ColumnDefinition(raw.alias)
	if raw.PrimaryKeyAlias != nil {
		c.IsPrimaryKey = c.IsPrimaryKey || *raw.PrimaryKeyAlias
	}
	if raw.UniqueAlias != nil {
		c.IsUnique = c.IsUnique || *raw.UniqueAlias
	}
	return nil
}

// allowedTypes are PostgreSQL types that can be used in table creation.
var allowedTypes = map[string]bool{
	"text": true, "integer": true, "bigint": true, "smallint": true,
	"boolean": true, "uuid": true, "timestamp": true, "timestamptz": true,
	"jsonb": true, "json": true, "real": true, "numeric": true,
	"date": true, "time": true, "bytea": true, "serial": true, "bigserial": true,
	"double precision": true, "character varying": true, "varchar": true,
}

// validateIdentifier checks that a name is a safe SQL identifier.
func validateIdentifier(name, kind string) error {
	if name == "" {
		return fmt.Errorf("%s name cannot be empty", kind)
	}
	if !validIdentRe.MatchString(name) {
		return fmt.Errorf("%s name %q contains invalid characters (use letters, digits, underscores)", kind, name)
	}
	if len(name) > 63 {
		return fmt.Errorf("%s name %q is too long (max 63 characters)", kind, name)
	}
	return nil
}

// validateColumnType checks that a type is in the allowed list.
func validateColumnType(colType string) error {
	lower := strings.ToLower(strings.TrimSpace(colType))
	if !allowedTypes[lower] {
		return fmt.Errorf("unsupported column type %q", colType)
	}
	return nil
}

// validateDefault checks that a default value expression is safe.
// Only allows simple literals and known function calls.
func validateDefault(def string) error {
	if def == "" {
		return nil
	}
	upper := strings.ToUpper(strings.TrimSpace(def))
	// Allow known safe defaults
	safe := []string{
		"NOW()", "CURRENT_TIMESTAMP", "TRUE", "FALSE",
		"UUID_GENERATE_V4()", "PUBLIC.UUID_GENERATE_V4()",
		"GEN_RANDOM_UUID()", "0", "1", "''",
		"'{}'::JSONB", "'{}'::JSON", "'[]'::JSONB", "'[]'::JSON",
	}
	for _, s := range safe {
		if upper == s {
			return nil
		}
	}
	// Allow simple string/numeric literals
	trimmed := strings.TrimSpace(def)
	if isSimpleLiteral(trimmed) {
		return nil
	}
	return fmt.Errorf("unsupported default value %q — use a literal or a known function like now(), gen_random_uuid()", def)
}

// isSimpleLiteral checks if a string is a simple SQL literal (number or quoted string).
func isSimpleLiteral(s string) bool {
	// Numeric
	if matched, _ := regexp.MatchString(`^-?\d+(\.\d+)?$`, s); matched {
		return true
	}
	// Single-quoted string (no embedded quotes to prevent injection)
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' && !strings.Contains(s[1:len(s)-1], "'") {
		return true
	}
	return false
}

// buildCreateTableSQL renders the CREATE TABLE statement for the given
// columns. Callers must validate identifiers/types first (CreateTable does).
// Pure (no DB) so the PRIMARY KEY / UNIQUE emission is directly testable.
func buildCreateTableSQL(schemaName, tableName string, columns []ColumnDefinition) string {
	qt := qualifiedTable(schemaName, tableName)
	var colDefs []string
	var pks []string

	for _, col := range columns {
		parts := []string{quoteIdent(col.Name), strings.ToUpper(col.Type)}
		if !col.Nullable {
			parts = append(parts, "NOT NULL")
		}
		if col.DefaultValue != "" {
			parts = append(parts, "DEFAULT "+col.DefaultValue)
		}
		colDefs = append(colDefs, strings.Join(parts, " "))
		if col.IsPrimaryKey {
			pks = append(pks, quoteIdent(col.Name))
		}
	}

	if len(pks) > 0 {
		colDefs = append(colDefs, fmt.Sprintf("PRIMARY KEY (%s)", strings.Join(pks, ", ")))
	}

	// Add UNIQUE constraints inline.
	//
	// Skip a column that is the whole primary key: a single-column PK
	// already guarantees uniqueness, so a second UNIQUE index would be
	// redundant (duplicate index, extra write cost, no added guarantee). A
	// column that is only PART of a composite PK is not unique on its own,
	// so it still gets its UNIQUE.
	//
	// Let Postgres name the constraint (plain `UNIQUE (col)`) rather than
	// an explicit uq_<table>_<col>: a generated name can exceed Postgres's
	// 63-byte identifier limit and silently truncate, and two long column
	// names on a long table name can truncate to the same string and fail
	// the whole CREATE. Postgres's own names are unique by construction.
	soleColPK := len(pks) == 1
	for _, col := range columns {
		if col.IsUnique && !(soleColPK && col.IsPrimaryKey) {
			colDefs = append(colDefs, fmt.Sprintf("UNIQUE (%s)", quoteIdent(col.Name)))
		}
	}

	return fmt.Sprintf("CREATE TABLE %s (\n  %s\n)", qt, strings.Join(colDefs, ",\n  "))
}

// CreateTable creates a new table in the tenant's schema with RLS enabled.
func CreateTable(ctx context.Context, pool *pgxpool.Pool, schemaName, tableName string, columns []ColumnDefinition) error {
	pool, perr := tenantDDLPool(ctx, pool)
	if perr != nil {
		return perr
	}
	if err := validateIdentifier(tableName, "table"); err != nil {
		return err
	}
	if reservedTableNames[tableName] {
		return &RefusedError{Err: fmt.Errorf("%w: %q is a reserved table name", ErrSystemTable, tableName)}
	}

	if len(columns) == 0 {
		return fmt.Errorf("at least one column is required")
	}

	// Validate all columns first.
	for _, col := range columns {
		if err := validateIdentifier(col.Name, "column"); err != nil {
			return err
		}
		if err := validateColumnType(col.Type); err != nil {
			return err
		}
		if err := validateDefault(col.DefaultValue); err != nil {
			return err
		}
	}

	// Check table doesn't already exist.
	var exists bool
	err := pool.QueryRow(ctx,
		`SELECT EXISTS (
			SELECT 1 FROM pg_catalog.pg_tables
			WHERE schemaname = $1 AND tablename = $2
		)`,
		schemaName, tableName,
	).Scan(&exists)
	if err != nil {
		return fmt.Errorf("check table existence: %w", err)
	}
	if exists {
		return fmt.Errorf("table %s already exists", tableName)
	}

	// Build CREATE TABLE SQL.
	qt := qualifiedTable(schemaName, tableName)
	createSQL := buildCreateTableSQL(schemaName, tableName, columns)

	return runDDL(ctx, pool, schemaName, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, createSQL); err != nil {
			return fmt.Errorf("create table: %w", err)
		}

		// Ownership convergence (#190 / migration 000063): hand the new
		// table to the per-tenant DDL role so tenant migrations can ALTER
		// it later. The console path runs as eurobase_migrator, a member of
		// the ddl role, so ALTER OWNER succeeds. Wrapped in a savepoint so
		// a missing ddl role (pre-000063 / local dev) degrades to a
		// migrator-owned table instead of aborting the whole create.
		// Not on a Team project's dedicated database: it has no
		// <schema>_ddl role; its tables stay owned by eurobase_owner.
		ownSQL := fmt.Sprintf("ALTER TABLE %s OWNER TO %s", qt, quoteIdent(schemaName+"_ddl"))
		if TenantPoolFromContext(ctx) != nil {
			// dedicated: skip
		} else if _, err := tx.Exec(ctx, "SAVEPOINT own_ddl"); err == nil {
			if _, err := tx.Exec(ctx, ownSQL); err != nil {
				slog.Warn("ownership convergence skipped (tenant ddl role unavailable)",
					"schema", schemaName, "table", tableName, "error", err)
				if _, rbErr := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT own_ddl"); rbErr != nil {
					return fmt.Errorf("rollback ownership savepoint: %w", rbErr)
				}
			} else {
				_, _ = tx.Exec(ctx, "RELEASE SAVEPOINT own_ddl")
			}
		}

		rlsSQL := fmt.Sprintf("ALTER TABLE %s ENABLE ROW LEVEL SECURITY", qt)
		if _, err := tx.Exec(ctx, rlsSQL); err != nil {
			return fmt.Errorf("enable RLS: %w", err)
		}

		for _, col := range columns {
			if col.ForeignKey == nil {
				continue
			}
			fk := col.ForeignKey
			onDelete := "NO ACTION"
			if fk.OnDelete != "" {
				onDelete = strings.ToUpper(fk.OnDelete)
			}
			fkSQL := fmt.Sprintf(
				"ALTER TABLE %s ADD CONSTRAINT %s FOREIGN KEY (%s) REFERENCES %s.%s(%s) ON DELETE %s",
				qt,
				quoteIdent(fmt.Sprintf("fk_%s_%s", tableName, col.Name)),
				quoteIdent(col.Name),
				quoteIdent(schemaName), quoteIdent(fk.ReferencedTable),
				quoteIdent(fk.ReferencedColumn),
				onDelete,
			)
			if _, err := tx.Exec(ctx, fkSQL); err != nil {
				return fmt.Errorf("add foreign key on %s: %w", col.Name, err)
			}
		}
		return nil
	})
}

// DropTable drops a table from the tenant's schema.
func DropTable(ctx context.Context, pool *pgxpool.Pool, schemaName, tableName string) error {
	pool, perr := tenantDDLPool(ctx, pool)
	if perr != nil {
		return perr
	}
	if err := validateIdentifier(tableName, "table"); err != nil {
		return err
	}

	if reservedTableNames[tableName] {
		return &RefusedError{Err: fmt.Errorf("%w: cannot drop system table %q", ErrSystemTable, tableName)}
	}

	// Verify table exists.
	if err := ValidateTable(ctx, pool, schemaName, tableName); err != nil {
		return err
	}

	qt := qualifiedTable(schemaName, tableName)
	sql := fmt.Sprintf("DROP TABLE %s", qt)
	return runDDL(ctx, pool, schemaName, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, sql); err != nil {
			return fmt.Errorf("drop table: %w", err)
		}
		return nil
	})
}

// AddColumn adds a column to an existing table.
func AddColumn(ctx context.Context, pool *pgxpool.Pool, schemaName, tableName string, col ColumnDefinition) error {
	pool, perr := tenantDDLPool(ctx, pool)
	if perr != nil {
		return perr
	}
	if err := validateIdentifier(tableName, "table"); err != nil {
		return err
	}
	if err := validateIdentifier(col.Name, "column"); err != nil {
		return err
	}
	if err := validateColumnType(col.Type); err != nil {
		return err
	}
	if err := validateDefault(col.DefaultValue); err != nil {
		return err
	}

	// Verify table exists.
	if err := ValidateTable(ctx, pool, schemaName, tableName); err != nil {
		return err
	}

	qt := qualifiedTable(schemaName, tableName)
	parts := []string{fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", qt, quoteIdent(col.Name), strings.ToUpper(col.Type))}
	if !col.Nullable {
		parts = append(parts, "NOT NULL")
	}
	if col.DefaultValue != "" {
		parts = append(parts, "DEFAULT "+col.DefaultValue)
	}

	sql := strings.Join(parts, " ")
	return runDDL(ctx, pool, schemaName, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, sql); err != nil {
			return fmt.Errorf("add column: %w", err)
		}
		return nil
	})
}

// DropColumn removes a column from a table.
func DropColumn(ctx context.Context, pool *pgxpool.Pool, schemaName, tableName, columnName string) error {
	pool, perr := tenantDDLPool(ctx, pool)
	if perr != nil {
		return perr
	}
	if err := validateIdentifier(tableName, "table"); err != nil {
		return err
	}
	if err := validateIdentifier(columnName, "column"); err != nil {
		return err
	}

	// Verify table and column exist.
	if err := ValidateTable(ctx, pool, schemaName, tableName); err != nil {
		return err
	}
	if err := ValidateColumns(ctx, pool, schemaName, tableName, []string{columnName}); err != nil {
		return err
	}

	qt := qualifiedTable(schemaName, tableName)
	sql := fmt.Sprintf("ALTER TABLE %s DROP COLUMN %s", qt, quoteIdent(columnName))
	return runDDL(ctx, pool, schemaName, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, sql); err != nil {
			return fmt.Errorf("drop column: %w", err)
		}
		return nil
	})
}

// RenameTable renames a table and its RLS policy.
func RenameTable(ctx context.Context, pool *pgxpool.Pool, schemaName, oldName, newName string) error {
	pool, perr := tenantDDLPool(ctx, pool)
	if perr != nil {
		return perr
	}
	if err := validateIdentifier(oldName, "table"); err != nil {
		return err
	}
	if err := validateIdentifier(newName, "table"); err != nil {
		return err
	}
	if reservedTableNames[oldName] {
		return &RefusedError{Err: fmt.Errorf("%w: cannot rename system table %q", ErrSystemTable, oldName)}
	}
	if reservedTableNames[newName] {
		return &RefusedError{Err: fmt.Errorf("%w: cannot rename to reserved table name %q", ErrSystemTable, newName)}
	}
	if oldName == newName {
		return fmt.Errorf("new name is the same as the current name")
	}

	if err := ValidateTable(ctx, pool, schemaName, oldName); err != nil {
		return err
	}

	// Check new name doesn't already exist.
	var exists bool
	if err := pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_tables WHERE schemaname = $1 AND tablename = $2)`,
		schemaName, newName,
	).Scan(&exists); err != nil {
		return fmt.Errorf("check table existence: %w", err)
	}
	if exists {
		return fmt.Errorf("table %s already exists", newName)
	}

	return runDDL(ctx, pool, schemaName, func(tx pgx.Tx) error {
		qt := qualifiedTable(schemaName, oldName)
		renameSQL := fmt.Sprintf("ALTER TABLE %s RENAME TO %s", qt, quoteIdent(newName))
		if _, err := tx.Exec(ctx, renameSQL); err != nil {
			return fmt.Errorf("rename table: %w", err)
		}

		// Rename the RLS policy (best-effort via savepoint so failure doesn't abort the tx).
		oldPolicy := fmt.Sprintf("tenant_isolation_%s", oldName)
		newPolicy := fmt.Sprintf("tenant_isolation_%s", newName)
		newQt := qualifiedTable(schemaName, newName)
		if _, err := tx.Exec(ctx, "SAVEPOINT rename_policy"); err == nil {
			policySQL := fmt.Sprintf("ALTER POLICY %s ON %s RENAME TO %s", quoteIdent(oldPolicy), newQt, quoteIdent(newPolicy))
			if _, err := tx.Exec(ctx, policySQL); err != nil {
				slog.Warn("failed to rename RLS policy (non-fatal)", "error", err)
				tx.Exec(ctx, "ROLLBACK TO SAVEPOINT rename_policy") //nolint:errcheck
			} else {
				tx.Exec(ctx, "RELEASE SAVEPOINT rename_policy") //nolint:errcheck
			}
		}
		return nil
	})
}

// RenameColumn renames a column in a table.
func RenameColumn(ctx context.Context, pool *pgxpool.Pool, schemaName, tableName, oldCol, newCol string) error {
	pool, perr := tenantDDLPool(ctx, pool)
	if perr != nil {
		return perr
	}
	if err := validateIdentifier(tableName, "table"); err != nil {
		return err
	}
	if err := validateIdentifier(oldCol, "column"); err != nil {
		return err
	}
	if err := validateIdentifier(newCol, "column"); err != nil {
		return err
	}
	if oldCol == newCol {
		return fmt.Errorf("new column name is the same as the current name")
	}

	if err := ValidateTable(ctx, pool, schemaName, tableName); err != nil {
		return err
	}
	if err := ValidateColumns(ctx, pool, schemaName, tableName, []string{oldCol}); err != nil {
		return err
	}

	qt := qualifiedTable(schemaName, tableName)
	sql := fmt.Sprintf("ALTER TABLE %s RENAME COLUMN %s TO %s", qt, quoteIdent(oldCol), quoteIdent(newCol))
	return runDDL(ctx, pool, schemaName, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, sql); err != nil {
			return fmt.Errorf("rename column: %w", err)
		}
		return nil
	})
}

// AlterColumnType changes the data type of a column.
func AlterColumnType(ctx context.Context, pool *pgxpool.Pool, schemaName, tableName, col, newType string) error {
	pool, perr := tenantDDLPool(ctx, pool)
	if perr != nil {
		return perr
	}
	if err := validateIdentifier(tableName, "table"); err != nil {
		return err
	}
	if err := validateIdentifier(col, "column"); err != nil {
		return err
	}
	if err := validateColumnType(newType); err != nil {
		return err
	}

	if err := ValidateTable(ctx, pool, schemaName, tableName); err != nil {
		return err
	}
	if err := ValidateColumns(ctx, pool, schemaName, tableName, []string{col}); err != nil {
		return err
	}

	qt := qualifiedTable(schemaName, tableName)
	sql := fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s TYPE %s USING %s::%s",
		qt, quoteIdent(col), strings.ToUpper(newType), quoteIdent(col), strings.ToUpper(newType))
	return runDDL(ctx, pool, schemaName, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, sql); err != nil {
			return fmt.Errorf("alter column type: %w", err)
		}
		return nil
	})
}

// AlterColumnNullable sets or drops the NOT NULL constraint on a column.
func AlterColumnNullable(ctx context.Context, pool *pgxpool.Pool, schemaName, tableName, col string, nullable bool) error {
	pool, perr := tenantDDLPool(ctx, pool)
	if perr != nil {
		return perr
	}
	if err := validateIdentifier(tableName, "table"); err != nil {
		return err
	}
	if err := validateIdentifier(col, "column"); err != nil {
		return err
	}

	if err := ValidateTable(ctx, pool, schemaName, tableName); err != nil {
		return err
	}
	if err := ValidateColumns(ctx, pool, schemaName, tableName, []string{col}); err != nil {
		return err
	}

	qt := qualifiedTable(schemaName, tableName)
	action := "SET NOT NULL"
	if nullable {
		action = "DROP NOT NULL"
	}
	sql := fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s %s", qt, quoteIdent(col), action)
	return runDDL(ctx, pool, schemaName, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, sql); err != nil {
			return fmt.Errorf("alter column nullable: %w", err)
		}
		return nil
	})
}

// validOnDelete lists the allowed ON DELETE actions for FK constraints.
var validOnDelete = map[string]bool{
	"CASCADE": true, "SET NULL": true, "RESTRICT": true, "NO ACTION": true,
}

// AddForeignKey adds a foreign key constraint to a column.
func AddForeignKey(ctx context.Context, pool *pgxpool.Pool, schemaName, tableName string, fk ForeignKeyDefinition) error {
	pool, perr := tenantDDLPool(ctx, pool)
	if perr != nil {
		return perr
	}
	if err := validateIdentifier(tableName, "table"); err != nil {
		return err
	}
	if err := validateIdentifier(fk.Column, "column"); err != nil {
		return err
	}
	if err := validateIdentifier(fk.ReferencedTable, "referenced table"); err != nil {
		return err
	}
	if err := validateIdentifier(fk.ReferencedColumn, "referenced column"); err != nil {
		return err
	}

	onDelete := "NO ACTION"
	if fk.OnDelete != "" {
		onDelete = strings.ToUpper(fk.OnDelete)
		if !validOnDelete[onDelete] {
			return fmt.Errorf("invalid ON DELETE action %q", fk.OnDelete)
		}
	}

	// Verify source table/column exist.
	if err := ValidateTable(ctx, pool, schemaName, tableName); err != nil {
		return err
	}
	if err := ValidateColumns(ctx, pool, schemaName, tableName, []string{fk.Column}); err != nil {
		return err
	}
	// Verify referenced table/column exist.
	if err := ValidateTable(ctx, pool, schemaName, fk.ReferencedTable); err != nil {
		return fmt.Errorf("referenced table: %w", err)
	}
	if err := ValidateColumns(ctx, pool, schemaName, fk.ReferencedTable, []string{fk.ReferencedColumn}); err != nil {
		return fmt.Errorf("referenced column: %w", err)
	}

	qt := qualifiedTable(schemaName, tableName)
	constraintName := fmt.Sprintf("fk_%s_%s", tableName, fk.Column)

	sql := fmt.Sprintf(
		"ALTER TABLE %s ADD CONSTRAINT %s FOREIGN KEY (%s) REFERENCES %s.%s(%s) ON DELETE %s",
		qt, quoteIdent(constraintName), quoteIdent(fk.Column),
		quoteIdent(schemaName), quoteIdent(fk.ReferencedTable), quoteIdent(fk.ReferencedColumn),
		onDelete,
	)
	return runDDL(ctx, pool, schemaName, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, sql); err != nil {
			return fmt.Errorf("add foreign key: %w", err)
		}
		return nil
	})
}

// DropConstraint drops a named constraint from a table (works for FK and UNIQUE).
func DropConstraint(ctx context.Context, pool *pgxpool.Pool, schemaName, tableName, constraintName string) error {
	pool, perr := tenantDDLPool(ctx, pool)
	if perr != nil {
		return perr
	}
	if err := validateIdentifier(tableName, "table"); err != nil {
		return err
	}
	if err := ValidateTable(ctx, pool, schemaName, tableName); err != nil {
		return err
	}

	qt := qualifiedTable(schemaName, tableName)
	sql := fmt.Sprintf("ALTER TABLE %s DROP CONSTRAINT %s", qt, quoteIdent(constraintName))
	return runDDL(ctx, pool, schemaName, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, sql); err != nil {
			return fmt.Errorf("drop constraint: %w", err)
		}
		return nil
	})
}

// AddUniqueConstraint adds a UNIQUE constraint to a column.
func AddUniqueConstraint(ctx context.Context, pool *pgxpool.Pool, schemaName, tableName, column string) error {
	pool, perr := tenantDDLPool(ctx, pool)
	if perr != nil {
		return perr
	}
	if err := validateIdentifier(tableName, "table"); err != nil {
		return err
	}
	if err := validateIdentifier(column, "column"); err != nil {
		return err
	}
	if err := ValidateTable(ctx, pool, schemaName, tableName); err != nil {
		return err
	}
	if err := ValidateColumns(ctx, pool, schemaName, tableName, []string{column}); err != nil {
		return err
	}

	qt := qualifiedTable(schemaName, tableName)
	constraintName := fmt.Sprintf("uq_%s_%s", tableName, column)
	sql := fmt.Sprintf("ALTER TABLE %s ADD CONSTRAINT %s UNIQUE (%s)", qt, quoteIdent(constraintName), quoteIdent(column))
	return runDDL(ctx, pool, schemaName, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, sql); err != nil {
			return fmt.Errorf("add unique constraint: %w", err)
		}
		return nil
	})
}

// CreateIndex creates an index on a column. If unique is true, creates a UNIQUE index.
func CreateIndex(ctx context.Context, pool *pgxpool.Pool, schemaName, tableName, column string, unique bool) error {
	pool, perr := tenantDDLPool(ctx, pool)
	if perr != nil {
		return perr
	}
	if err := validateIdentifier(tableName, "table"); err != nil {
		return err
	}
	if err := validateIdentifier(column, "column"); err != nil {
		return err
	}
	if err := ValidateTable(ctx, pool, schemaName, tableName); err != nil {
		return err
	}
	if err := ValidateColumns(ctx, pool, schemaName, tableName, []string{column}); err != nil {
		return err
	}

	qt := qualifiedTable(schemaName, tableName)
	indexName := fmt.Sprintf("idx_%s_%s", tableName, column)
	uniqueKw := ""
	if unique {
		uniqueKw = "UNIQUE "
	}
	sql := fmt.Sprintf("CREATE %sINDEX %s ON %s (%s)", uniqueKw, quoteIdent(indexName), qt, quoteIdent(column))
	return runDDL(ctx, pool, schemaName, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, sql); err != nil {
			return fmt.Errorf("create index: %w", err)
		}
		return nil
	})
}

// DropIndex drops an index from the schema.
func DropIndex(ctx context.Context, pool *pgxpool.Pool, schemaName, indexName string) error {
	pool, perr := tenantDDLPool(ctx, pool)
	if perr != nil {
		return perr
	}
	sql := fmt.Sprintf("DROP INDEX %s.%s", quoteIdent(schemaName), quoteIdent(indexName))
	return runDDL(ctx, pool, schemaName, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, sql); err != nil {
			return fmt.Errorf("drop index: %w", err)
		}
		return nil
	})
}

// DBTrigger describes a row- or statement-level trigger attached to a table.
//
// Events is the list of operations the trigger fires on (INSERT, UPDATE,
// DELETE, TRUNCATE — Postgres allows multiple per trigger via OR).
// WhenClause is the optional WHEN expression as text, e.g.
// "(OLD.email IS DISTINCT FROM NEW.email)".
type DBTrigger struct {
	Name           string   `json:"name"`
	Table          string   `json:"table"`
	FunctionSchema string   `json:"function_schema"`
	FunctionName   string   `json:"function_name"`
	Timing         string   `json:"timing"` // BEFORE | AFTER | INSTEAD OF
	Events         []string `json:"events"` // subset of INSERT/UPDATE/DELETE/TRUNCATE
	Level          string   `json:"level"`  // ROW | STATEMENT
	WhenClause     *string  `json:"when_clause,omitempty"`
	// Enabled is pg_trigger.tgenabled in ALTER TABLE terms: "enabled"
	// (fires for normal writes), "disabled" (never fires), "replica"
	// (fires only with session_replication_role = replica) or "always".
	// The platform never changes session_replication_role, so a trigger
	// fires for the project's writes when this is "enabled" or "always".
	Enabled string `json:"enabled"`
}

// allowedTriggerTimings is the closed set of trigger timings the platform
// will issue. INSTEAD OF is included for completeness even though it only
// applies to views (which the console doesn't currently expose) — keeps
// the validator honest if views land later.
var allowedTriggerTimings = map[string]bool{"BEFORE": true, "AFTER": true, "INSTEAD OF": true}

// allowedTriggerEvents are the row operations a trigger can fire on.
var allowedTriggerEvents = map[string]bool{"INSERT": true, "UPDATE": true, "DELETE": true, "TRUNCATE": true}

// allowedTriggerLevels are the two trigger granularities.
var allowedTriggerLevels = map[string]bool{"ROW": true, "STATEMENT": true}

// GetTableTriggers returns user-defined triggers attached to the given
// table. Internal triggers (RI/FK constraint enforcement, etc.) are
// excluded via tgisinternal=false so the list matches what a user
// authored, not what Postgres added implicitly when creating constraints.
//
// pg_trigger.tgtype is a bitmask:
//
//	bit 0 (1)  — ROW (else STATEMENT)
//	bit 1 (2)  — BEFORE
//	bit 2 (4)  — INSERT
//	bit 3 (8)  — DELETE
//	bit 4 (16) — UPDATE
//	bit 5 (32) — TRUNCATE
//	bit 6 (64) — INSTEAD OF
//
// Decoded into the structured DBTrigger fields below.
func GetTableTriggers(ctx context.Context, pool *pgxpool.Pool, schemaName, tableName string) ([]DBTrigger, error) {
	byTable, err := schemaTriggers(ctx, pool, schemaName, &tableName)
	if err != nil {
		return nil, err
	}
	if t := byTable[tableName]; t != nil {
		return t, nil
	}
	return make([]DBTrigger, 0), nil
}

// schemaTriggers returns the user-defined triggers of every table in the
// schema (or of one table), keyed by table. Same rules as GetTableTriggers.
func schemaTriggers(ctx context.Context, pool *pgxpool.Pool, schemaName string, table *string) (map[string][]DBTrigger, error) {
	pool, perr := tenantDDLPool(ctx, pool)
	if perr != nil {
		return nil, perr
	}
	rows, err := pool.Query(ctx,
		`SELECT c.relname,
		        t.tgname,
		        ns_p.nspname AS function_schema,
		        p.proname    AS function_name,
		        CASE WHEN (t.tgtype & 64) <> 0 THEN 'INSTEAD OF'
		             WHEN (t.tgtype & 2)  <> 0 THEN 'BEFORE'
		             ELSE 'AFTER' END AS timing,
		        CASE WHEN (t.tgtype & 1)  <> 0 THEN 'ROW' ELSE 'STATEMENT' END AS level,
		        ARRAY_REMOVE(ARRAY[
		            CASE WHEN (t.tgtype & 4)  <> 0 THEN 'INSERT'   END,
		            CASE WHEN (t.tgtype & 16) <> 0 THEN 'UPDATE'   END,
		            CASE WHEN (t.tgtype & 8)  <> 0 THEN 'DELETE'   END,
		            CASE WHEN (t.tgtype & 32) <> 0 THEN 'TRUNCATE' END
		        ], NULL) AS events,
		        -- pg_get_expr can't print a trigger's WHEN (NEW/OLD are two
		        -- relations: error 22023), so it's taken from the definition.
		        CASE WHEN t.tgqual IS NOT NULL
		             THEN substring(pg_get_triggerdef(t.oid) from 'WHEN \((.*)\) EXECUTE ')
		        END AS when_clause,
		        CASE t.tgenabled WHEN 'O' THEN 'enabled'
		                         WHEN 'D' THEN 'disabled'
		                         WHEN 'R' THEN 'replica'
		                         WHEN 'A' THEN 'always' END AS enabled
		   FROM pg_trigger t
		   JOIN pg_class      c    ON c.oid = t.tgrelid
		   JOIN pg_namespace  ns_c ON ns_c.oid = c.relnamespace
		   JOIN pg_proc       p    ON p.oid = t.tgfoid
		   JOIN pg_namespace  ns_p ON ns_p.oid = p.pronamespace
		  WHERE ns_c.nspname = $1
		    AND ($2::text IS NULL OR c.relname = $2)
		    AND NOT t.tgisinternal
		  ORDER BY c.relname, t.tgname`, schemaName, table,
	)
	if err != nil {
		return nil, fmt.Errorf("query triggers: %w", err)
	}
	defer rows.Close()

	out := make(map[string][]DBTrigger)
	for rows.Next() {
		var tbl string
		var tr DBTrigger
		if err := rows.Scan(&tbl, &tr.Name, &tr.FunctionSchema, &tr.FunctionName,
			&tr.Timing, &tr.Level, &tr.Events, &tr.WhenClause, &tr.Enabled); err != nil {
			return nil, fmt.Errorf("scan trigger: %w", err)
		}
		tr.Table = tbl
		out[tbl] = append(out[tbl], tr)
	}
	return out, rows.Err()
}

// ListTriggerFunctions returns the SQL/PL-pgSQL functions in the given
// schema that return `trigger` — i.e. the candidates a "+ New Trigger"
// UI can attach to a table. Same exclusions as ListFunctions (extension
// dependency, language whitelist) so the picker is honest.
func ListTriggerFunctions(ctx context.Context, pool *pgxpool.Pool, schemaName string) ([]DBFunction, error) {
	pool, perr := tenantDDLPool(ctx, pool)
	if perr != nil {
		return nil, perr
	}
	rows, err := pool.Query(ctx,
		`SELECT p.proname,
		        l.lanname,
		        pg_get_function_result(p.oid)
		   FROM pg_proc p
		   JOIN pg_namespace n ON n.oid = p.pronamespace
		   JOIN pg_language  l ON l.oid = p.prolang
		  WHERE n.nspname = $1
		    AND l.lanname IN ('sql', 'plpgsql')
		    AND pg_get_function_result(p.oid) = 'trigger'
		    AND NOT EXISTS (
		          SELECT 1
		            FROM pg_depend d
		           WHERE d.classid    = 'pg_proc'::regclass
		             AND d.objid      = p.oid
		             AND d.refclassid = 'pg_extension'::regclass
		    )
		  ORDER BY p.proname`, schemaName)
	if err != nil {
		return nil, fmt.Errorf("list trigger functions: %w", err)
	}
	defer rows.Close()

	funcs := make([]DBFunction, 0)
	for rows.Next() {
		var f DBFunction
		if err := rows.Scan(&f.Name, &f.Language, &f.ReturnType); err != nil {
			return nil, fmt.Errorf("scan trigger function: %w", err)
		}
		funcs = append(funcs, f)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return funcs, nil
}

// CreateTriggerRequest describes a trigger to create.
type CreateTriggerRequest struct {
	Name         string   `json:"name"`
	Table        string   `json:"table"`
	FunctionName string   `json:"function_name"`
	Timing       string   `json:"timing"` // BEFORE | AFTER | INSTEAD OF
	Events       []string `json:"events"` // INSERT, UPDATE, DELETE, TRUNCATE
	Level        string   `json:"level"`  // ROW | STATEMENT
	WhenClause   string   `json:"when_clause,omitempty"`
}

// CreateTrigger attaches a trigger to a table, calling a function in the
// same schema. The function must already exist and return `trigger`.
//
// The WHEN clause is passed through verbatim (only wrapped in parens). It
// is a SQL expression and we can't parameterise it; the security model
// matches CreateFunction's body input — this endpoint is platform-admin
// authed and the SQL is executed as the gateway role inside the tenant
// schema only. Use ListTriggerFunctions to populate a picker so the
// caller doesn't typo a name.
func CreateTrigger(ctx context.Context, pool *pgxpool.Pool, schemaName string, req CreateTriggerRequest) error {
	pool, perr := tenantDDLPool(ctx, pool)
	if perr != nil {
		return perr
	}
	if err := validateIdentifier(req.Name, "trigger"); err != nil {
		return err
	}
	if err := validateIdentifier(req.Table, "table"); err != nil {
		return err
	}
	if err := validateIdentifier(req.FunctionName, "function"); err != nil {
		return err
	}

	timing := strings.ToUpper(strings.TrimSpace(req.Timing))
	level := strings.ToUpper(strings.TrimSpace(req.Level))
	if !allowedTriggerTimings[timing] {
		return fmt.Errorf("invalid timing %q (allowed: BEFORE, AFTER, INSTEAD OF)", req.Timing)
	}
	if !allowedTriggerLevels[level] {
		return fmt.Errorf("invalid level %q (allowed: ROW, STATEMENT)", req.Level)
	}
	if len(req.Events) == 0 {
		return fmt.Errorf("at least one event is required")
	}
	events := make([]string, 0, len(req.Events))
	seen := make(map[string]bool, len(req.Events))
	for _, e := range req.Events {
		eu := strings.ToUpper(strings.TrimSpace(e))
		if !allowedTriggerEvents[eu] {
			return fmt.Errorf("invalid event %q (allowed: INSERT, UPDATE, DELETE, TRUNCATE)", e)
		}
		if seen[eu] {
			continue
		}
		seen[eu] = true
		events = append(events, eu)
	}

	if err := ValidateTable(ctx, pool, schemaName, req.Table); err != nil {
		return err
	}

	// Confirm the function exists and returns trigger before issuing the
	// CREATE TRIGGER. Postgres would error with a less obvious message
	// otherwise (e.g. "function ... does not exist" pointing at a zero-arg
	// signature when the user created a different one).
	var returnType string
	err := pool.QueryRow(ctx,
		`SELECT pg_get_function_result(p.oid)
		   FROM pg_proc p
		   JOIN pg_namespace n ON n.oid = p.pronamespace
		  WHERE n.nspname = $1 AND p.proname = $2`,
		schemaName, req.FunctionName,
	).Scan(&returnType)
	if err != nil {
		return fmt.Errorf("function %q not found in schema", req.FunctionName)
	}
	if returnType != "trigger" {
		return fmt.Errorf("function %q does not return trigger (returns %s)", req.FunctionName, returnType)
	}

	qt := qualifiedTable(schemaName, req.Table)
	eventClause := strings.Join(events, " OR ")

	var b strings.Builder
	fmt.Fprintf(&b, "CREATE TRIGGER %s %s %s ON %s FOR EACH %s",
		quoteIdent(req.Name), timing, eventClause, qt, level)
	if when := strings.TrimSpace(req.WhenClause); when != "" {
		fmt.Fprintf(&b, " WHEN (%s)", when)
	}
	fmt.Fprintf(&b, " EXECUTE FUNCTION %s.%s()",
		quoteIdent(schemaName), quoteIdent(req.FunctionName))

	stmt := b.String()
	return runDDL(ctx, pool, schemaName, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("create trigger: %w", err)
		}
		return nil
	})
}

// DropTrigger removes a trigger from a table. Both identifiers are
// validated before the SQL is issued.
func DropTrigger(ctx context.Context, pool *pgxpool.Pool, schemaName, tableName, triggerName string) error {
	pool, perr := tenantDDLPool(ctx, pool)
	if perr != nil {
		return perr
	}
	if err := validateIdentifier(tableName, "table"); err != nil {
		return err
	}
	if err := validateIdentifier(triggerName, "trigger"); err != nil {
		return err
	}
	qt := qualifiedTable(schemaName, tableName)
	sql := fmt.Sprintf("DROP TRIGGER %s ON %s", quoteIdent(triggerName), qt)
	return runDDL(ctx, pool, schemaName, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, sql); err != nil {
			return fmt.Errorf("drop trigger: %w", err)
		}
		return nil
	})
}

// DBFunction represents a PostgreSQL function in a schema.
type DBFunction struct {
	Name       string `json:"name"`
	Language   string `json:"language"`
	ReturnType string `json:"return_type"`
	// Arguments are the identity arguments (e.g. "team_id uuid"); they
	// tell overloads apart (#820).
	Arguments string `json:"arguments"`
	// Security is "invoker" or "definer".
	Security string `json:"security"`
	// Definition is the full CREATE OR REPLACE FUNCTION statement —
	// only from GetFunctions, not the list.
	Definition string `json:"definition,omitempty"`
	// Platform marks the RLS helpers the platform installs in every
	// project (auth_uid / auth_role / auth_email): readable, never
	// replaced or dropped by the project. Only from GetFunctions.
	Platform bool `json:"platform,omitempty"`
}

// ListFunctions returns user-authored RPC-callable functions in the
// given schema.
//
// The Cron & RPC UI describes this list as "reusable PostgreSQL
// functions, callable from cron jobs or the SDK via eb.db.rpc('name')".
// Anything else is excluded:
//
//   - Extension-provided functions (citext_*, uuid_*, gen_random_uuid,
//     …): anything with a pg_depend row to pg_extension. Extensions
//     install into whatever schema they target, so the tenant schema
//     can fill up with dozens of system functions the user didn't create.
//   - Non-user languages (C, internal): catches extension functions
//     that might predate a pg_depend entry, plus the few built-in
//     casts that show up in `information_schema.routines`.
//   - Platform-provisioned helpers (auth_uid, auth_role, auth_email),
//     excluded by name. Ownership can't tell them apart: on the shared
//     cluster console/MCP/SDK DDL runs as eurobase_migrator (#40–#42), the
//     same owner as the helpers; on a dedicated database both are owned by
//     eurobase_owner. (The previous owner filter joined pg_authid, which is
//     superuser-only: the query failed for every runtime role, the error
//     surfaced only in the unchecked rows.Err(), and the list was always
//     silently empty.)
//   - Trigger functions (RETURNS trigger): invoked by the trigger
//     system, never by eb.db.rpc(). Showing them here is misleading —
//     they belong with the table they're attached to, not in the
//     RPC list.
//
// Limited to SQL and PL/pgSQL — the same languages CreateFunction
// allows the user to author, so the list and create surfaces stay
// symmetric.
func ListFunctions(ctx context.Context, pool *pgxpool.Pool, schemaName string) ([]DBFunction, error) {
	pool, perr := tenantDDLPool(ctx, pool)
	if perr != nil {
		return nil, perr
	}
	rows, err := pool.Query(ctx, `SELECT `+functionColumns+`, ''`+functionFromWhere+` ORDER BY p.proname, 4`, schemaName)
	if err != nil {
		return nil, fmt.Errorf("list functions: %w", err)
	}
	defer rows.Close()

	funcs := make([]DBFunction, 0)
	for rows.Next() {
		var f DBFunction
		if err := rows.Scan(&f.Name, &f.Language, &f.ReturnType, &f.Arguments, &f.Security, &f.Definition); err != nil {
			return nil, fmt.Errorf("scan function: %w", err)
		}
		funcs = append(funcs, f)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return funcs, nil
}

// functionColumns / functionFromWhere select what ListFunctions shows: SQL
// and PL/pgSQL in the project's own schema, minus platform helpers,
// trigger functions and extension members. $1 is the schema.
const functionColumns = `p.proname,
		        l.lanname,
		        pg_get_function_result(p.oid),
		        pg_get_function_identity_arguments(p.oid),
		        CASE WHEN p.prosecdef THEN 'definer' ELSE 'invoker' END`

const functionInSchema = `
		   FROM pg_proc p
		   JOIN pg_namespace n ON n.oid = p.pronamespace
		   JOIN pg_language  l ON l.oid = p.prolang
		  WHERE n.nspname = $1
		    AND l.lanname IN ('sql', 'plpgsql')
		    AND NOT EXISTS (
		          SELECT 1
		            FROM pg_depend d
		           WHERE d.classid    = 'pg_proc'::regclass
		             AND d.objid      = p.oid
		             AND d.refclassid = 'pg_extension'::regclass
		    )`

const functionFromWhere = functionInSchema + `
		    AND p.proname NOT IN ('auth_uid', 'auth_role', 'auth_email') -- platformHelperFunctions
		    AND pg_get_function_result(p.oid) <> 'trigger'`

// GetFunctions returns every function called name in the schema (one per
// overload) with its definition (#820). The definition is read by the
// platform with pg_get_functiondef — customer SQL can't reach the
// catalog. Besides what ListFunctions shows it also answers for trigger
// functions (listed at /schema/functions/triggers) and the platform's RLS
// helpers (Platform set), so a project can read everything its policies
// and triggers call. Still only the project's own schema, never
// extension members.
func GetFunctions(ctx context.Context, pool *pgxpool.Pool, schemaName, name string) ([]DBFunction, error) {
	pool, perr := tenantDDLPool(ctx, pool)
	if perr != nil {
		return nil, perr
	}
	rows, err := pool.Query(ctx,
		`SELECT `+functionColumns+`, pg_get_functiondef(p.oid)`+functionInSchema+` AND p.proname = $2 ORDER BY 4`,
		schemaName, name)
	if err != nil {
		return nil, fmt.Errorf("get function: %w", err)
	}
	defer rows.Close()
	funcs := make([]DBFunction, 0)
	for rows.Next() {
		var f DBFunction
		if err := rows.Scan(&f.Name, &f.Language, &f.ReturnType, &f.Arguments, &f.Security, &f.Definition); err != nil {
			return nil, fmt.Errorf("scan function: %w", err)
		}
		f.Platform = platformHelperFunctions[f.Name]
		funcs = append(funcs, f)
	}
	return funcs, rows.Err()
}

// CreateFunctionRequest describes a zero-arg function to create.
type CreateFunctionRequest struct {
	Name     string `json:"name"`
	Body     string `json:"body"`
	Returns  string `json:"returns"`
	Language string `json:"language"`
}

// allowedFunctionLanguages are the languages permitted for user functions.
var allowedFunctionLanguages = map[string]bool{
	"sql":     true,
	"plpgsql": true,
}

// allowedReturnTypes are the return types permitted for user functions.
var allowedReturnTypes = map[string]bool{
	"void":    true,
	"text":    true,
	"integer": true,
	"bigint":  true,
	"boolean": true,
	"jsonb":   true,
	"json":    true,
	"numeric": true,
	"trigger": true,
}

// CreateFunction creates or replaces a zero-argument function in the schema.
func CreateFunction(ctx context.Context, pool *pgxpool.Pool, schemaName string, req CreateFunctionRequest) error {
	pool, perr := tenantDDLPool(ctx, pool)
	if perr != nil {
		return perr
	}
	if platformHelperFunctions[req.Name] {
		return refusedf("function name %q is reserved by the platform", req.Name)
	}
	if err := validateIdentifier(req.Name, "function"); err != nil {
		return refused(err)
	}

	lang := strings.ToLower(strings.TrimSpace(req.Language))
	if lang == "" {
		lang = "plpgsql"
	}
	if !allowedFunctionLanguages[lang] {
		return refusedf("unsupported language %q; use 'sql' or 'plpgsql'", req.Language)
	}

	returns := strings.ToLower(strings.TrimSpace(req.Returns))
	if returns == "" {
		returns = "void"
	}
	if !allowedReturnTypes[returns] {
		return refusedf("unsupported return type %q", req.Returns)
	}

	if strings.TrimSpace(req.Body) == "" {
		return refusedf("function body cannot be empty")
	}

	// Reject dollar-quoting in body to prevent escaping out of the $$ block.
	if strings.Contains(req.Body, "$$") {
		return refusedf("function body cannot contain '$$'")
	}

	// A function body runs as the caller (the tenant's own role), so it
	// must not change role/session identity, search_path, privileges or
	// ownership, or flip a session GUC. Most importantly it must not reach
	// set_config / app.intent — the only predicate guarding the credential
	// tables (migration 000055). Defense in depth alongside migration
	// 000147, which revokes those tables from the function-running role.
	if err := ValidateNoPrivilegeStatementsInFunctionBody(req.Body); err != nil {
		return refused(err)
	}

	createSQL := fmt.Sprintf(
		"CREATE OR REPLACE FUNCTION %s.%s() RETURNS %s LANGUAGE %s AS $$ %s $$",
		quoteIdent(schemaName), quoteIdent(req.Name),
		returns, lang, req.Body,
	)

	// Set search_path to the tenant schema so unqualified table references
	// in the function body (e.g. "SELECT * FROM categories") resolve
	// correctly. Use a transaction so the search_path resets automatically.
	return runDDL(ctx, pool, schemaName, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL search_path TO "+TenantSearchPath(schemaName, true)); err != nil {
			return fmt.Errorf("set search_path: %w", err)
		}
		if _, err := tx.Exec(ctx, createSQL); err != nil {
			return fmt.Errorf("create function: %w", err)
		}
		return nil
	})
}

// DropFunction drops a zero-argument function from the schema.
func DropFunction(ctx context.Context, pool *pgxpool.Pool, schemaName, funcName string) error {
	pool, perr := tenantDDLPool(ctx, pool)
	if perr != nil {
		return perr
	}
	if platformHelperFunctions[funcName] {
		return fmt.Errorf("function name %q is reserved by the platform", funcName)
	}
	if err := validateIdentifier(funcName, "function"); err != nil {
		return err
	}

	sql := fmt.Sprintf("DROP FUNCTION IF EXISTS %s.%s()", quoteIdent(schemaName), quoteIdent(funcName))
	return runDDL(ctx, pool, schemaName, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, sql); err != nil {
			return fmt.Errorf("drop function: %w", err)
		}
		return nil
	})
}

// AlterColumnDefault sets or drops the default value of a column.
func AlterColumnDefault(ctx context.Context, pool *pgxpool.Pool, schemaName, tableName, col string, defaultVal *string) error {
	pool, perr := tenantDDLPool(ctx, pool)
	if perr != nil {
		return perr
	}
	if err := validateIdentifier(tableName, "table"); err != nil {
		return err
	}
	if err := validateIdentifier(col, "column"); err != nil {
		return err
	}

	if err := ValidateTable(ctx, pool, schemaName, tableName); err != nil {
		return err
	}
	if err := ValidateColumns(ctx, pool, schemaName, tableName, []string{col}); err != nil {
		return err
	}

	qt := qualifiedTable(schemaName, tableName)
	var sql string
	if defaultVal == nil {
		sql = fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s DROP DEFAULT", qt, quoteIdent(col))
	} else {
		if err := validateDefault(*defaultVal); err != nil {
			return err
		}
		sql = fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s SET DEFAULT %s", qt, quoteIdent(col), *defaultVal)
	}
	return runDDL(ctx, pool, schemaName, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, sql); err != nil {
			return fmt.Errorf("alter column default: %w", err)
		}
		return nil
	})
}

// RLSPolicy represents a PostgreSQL RLS policy.
type RLSPolicy struct {
	Name       string `json:"name"`
	Command    string `json:"command"`    // SELECT, INSERT, UPDATE, DELETE, ALL
	Permissive bool   `json:"permissive"` // true=PERMISSIVE, false=RESTRICTIVE
	Qual       string `json:"qual"`       // USING clause
	WithCheck  string `json:"with_check"` // WITH CHECK clause
}

// RLSAuditEntry describes the RLS posture of a single table.
type RLSAuditEntry struct {
	TableName  string `json:"table_name"`
	RLSEnabled bool   `json:"rls_enabled"`
	// ForceRLS: FORCE ROW LEVEL SECURITY is set, so the table's owner
	// (console SQL, migrations) is subject to the policies too.
	ForceRLS    bool   `json:"force_rls"`
	PolicyCount int    `json:"policy_count"`
	Severity    string `json:"severity"` // "ok" | "warning" | "critical"
	Message     string `json:"message"`
	// NestedChecks estimates how far reading the table expands through
	// policies that read other protected tables: the number the
	// expansion guard compares with its limit (rls_expansion.go).
	NestedChecks int64 `json:"nested_checks"`
	// NestedChecksLevel: "ok", "high" (above half the limit), "over"
	// (above the limit), "paused" (the platform paused the table's
	// policies; NestedChecks is the estimate they had) or "unknown" (the
	// estimate couldn't be read).
	NestedChecksLevel string `json:"nested_checks_level"`
}

// RLSNestedObject is a view or partitioned table the audit doesn't list
// as a table but the expansion guard checks too, reported when it is
// above half the limit.
type RLSNestedObject struct {
	Name              string `json:"name"`
	Kind              string `json:"kind"` // "view" | "table" (partitioned)
	NestedChecks      int64  `json:"nested_checks"`
	NestedChecksLevel string `json:"nested_checks_level"`
}

// rlsNestedChecksLevel grades an expansion estimate against the guard's
// limit.
func rlsNestedChecksLevel(e int64) string {
	switch {
	case e > rlsExpansionLimit:
		return "over"
	case e > rlsExpansionLimit/2:
		return "high"
	default:
		return "ok"
	}
}

// RLSExpansionLimit is the guard's limit on a table's nested
// row-level-security checks (refused above it on the shared cluster).
const RLSExpansionLimit = rlsExpansionLimit

// rlsExpansionByTable reads the schema's policy graph from the catalog and
// returns each table's estimate by name. The audit's pool reads the
// catalog directly (developer login on the shared cluster, the owner on a
// dedicated database).
func rlsExpansionByTable(ctx context.Context, pool *pgxpool.Pool, schemaName string) (map[string]int64, map[string]bool, error) {
	rows, err := pool.Query(ctx,
		`WITH ns AS (SELECT n.oid FROM pg_catalog.pg_namespace n WHERE n.nspname = $1)`+rlsGraphSelects, schemaName)
	if err != nil {
		return nil, nil, fmt.Errorf("query rls graph: %w", err)
	}
	defer rows.Close()
	graph := newRLSGraph()
	for rows.Next() {
		var kind, key, name string
		var options []string
		if err := rows.Scan(&kind, &key, &name, &options); err != nil {
			return nil, nil, fmt.Errorf("scan rls graph row: %w", err)
		}
		graph.add(kind, key, name, options)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("query rls graph: %w", err)
	}
	out := make(map[string]int64, len(graph.names))
	views := map[string]bool{}
	for oid, e := range graph.expansion() {
		out[graph.names[oid]] = e
		if _, ok := graph.views[oid]; ok {
			views[graph.names[oid]] = true
		}
	}
	return out, views, nil
}

// auditPlatformTables are tenant-schema tables managed by the platform; they
// get their own policies during provisioning and don't need to appear in the
// self-serve RLS audit (which flags developer-owned tables).
var auditPlatformTables = internalTenantTables

// AuditRLS returns an RLS-posture snapshot for every user-facing table in the
// tenant schema. Use it to surface tables where RLS is disabled or has no
// policies — the "silent multi-tenant data leak" class of bug.
func AuditRLS(ctx context.Context, pool *pgxpool.Pool, schemaName string) ([]RLSAuditEntry, error) {
	entries, _, err := AuditRLSWithObjects(ctx, pool, schemaName)
	return entries, err
}

// AuditRLSWithObjects is AuditRLS plus the views and partitioned tables
// whose nested-check estimate is above half the limit.
func AuditRLSWithObjects(ctx context.Context, pool *pgxpool.Pool, schemaName string) ([]RLSAuditEntry, []RLSNestedObject, error) {
	shared := pool
	pool, perr := tenantDDLPool(ctx, pool)
	if perr != nil {
		return nil, nil, perr
	}
	rows, err := pool.Query(ctx,
		`SELECT c.relname, c.relrowsecurity, c.relforcerowsecurity, COALESCE(p.policy_count, 0)
		 FROM pg_class c
		 JOIN pg_namespace n ON n.oid = c.relnamespace
		 LEFT JOIN (
		     SELECT polrelid, COUNT(*) AS policy_count
		     FROM pg_policy
		     GROUP BY polrelid
		 ) p ON p.polrelid = c.oid
		 WHERE n.nspname = $1 AND c.relkind = 'r'
		 ORDER BY c.relname`, schemaName)
	if err != nil {
		return nil, nil, fmt.Errorf("query rls audit: %w", err)
	}
	defer rows.Close()

	out := make([]RLSAuditEntry, 0)
	for rows.Next() {
		var e RLSAuditEntry
		if err := rows.Scan(&e.TableName, &e.RLSEnabled, &e.ForceRLS, &e.PolicyCount); err != nil {
			return nil, nil, fmt.Errorf("scan rls audit row: %w", err)
		}
		if auditPlatformTables[e.TableName] {
			continue
		}
		switch {
		case !e.RLSEnabled:
			e.Severity = "critical"
			e.Message = "RLS is disabled — any end-user can read or modify this table."
		case e.PolicyCount == 0:
			e.Severity = "warning"
			e.Message = "RLS is enabled but no policies exist — end-users cannot access the table. Apply a policy preset or deliberately leave it service-role-only."
		default:
			e.Severity = "ok"
			e.Message = ""
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	rows.Close()
	// The estimate is extra information: if it can't be read, the audit
	// still answers (level "unknown").
	nested, views, err := rlsExpansionByTable(ctx, pool, schemaName)
	if err != nil {
		slog.Warn("rls audit: nested-check estimate unavailable", "schema", schemaName, "error", err)
		for i := range out {
			out[i].NestedChecksLevel = "unknown"
		}
		return out, nil, nil
	}
	listed := make(map[string]bool, len(out))
	for i := range out {
		listed[out[i].TableName] = true
		e := nested[out[i].TableName]
		if e == 0 {
			e = 1
		}
		out[i].NestedChecks = e
		out[i].NestedChecksLevel = rlsNestedChecksLevel(e)
	}
	// Tables the platform paused (their policies swapped for one that
	// refuses, 000187) read as 1: report them with the estimate they had.
	// Only on the shared cluster, where pausing happens.
	if !dedicatedDatabase(ctx) {
		paused, perr := pausedRLSTables(ctx, shared, schemaName)
		var pgErr *pgconn.PgError
		if perr != nil && !(errors.As(perr, &pgErr) && pgErr.Code == "42P01") { // 42P01: before 000187
			slog.Warn("rls audit: paused tables unavailable", "schema", schemaName, "error", perr)
		}
		for i := range out {
			if e, ok := paused[out[i].TableName]; ok {
				out[i].NestedChecks = e
				out[i].NestedChecksLevel = "paused"
			}
		}
	}
	var objects []RLSNestedObject
	for name, e := range nested {
		if listed[name] || auditPlatformTables[name] {
			continue
		}
		lvl := rlsNestedChecksLevel(e)
		if lvl == "ok" {
			continue
		}
		kind := "table"
		if views[name] {
			kind = "view"
		}
		objects = append(objects, RLSNestedObject{Name: name, Kind: kind, NestedChecks: e, NestedChecksLevel: lvl})
	}
	sort.Slice(objects, func(i, j int) bool { return objects[i].Name < objects[j].Name })
	return out, objects, nil
}

// pausedRLSTables returns the schema's tables whose policies the platform
// paused and hasn't restored, with the estimate they had.
func pausedRLSTables(ctx context.Context, pool *pgxpool.Pool, schemaName string) (map[string]int64, error) {
	rows, err := pool.Query(ctx,
		`SELECT table_name, max(estimate) FROM public.blocked_rls_policies
		  WHERE schema_name = $1 AND restored_at IS NULL GROUP BY table_name`, schemaName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var name string
		var e int64
		if err := rows.Scan(&name, &e); err != nil {
			return nil, err
		}
		out[name] = e
	}
	return out, rows.Err()
}

// ownerColumnCandidates is the list of column names we auto-detect as the
// owner column for the default owner_access RLS preset on CREATE TABLE.
// First match wins.
var ownerColumnCandidates = []string{"user_id", "owner_id", "created_by"}

// detectOwnerColumn returns the first owner-style column present in the
// provided column list, or "" if none match. Used to auto-apply the
// owner_access preset on new tables created via the DDL endpoint.
func detectOwnerColumn(columns []ColumnDefinition) string {
	names := make(map[string]bool, len(columns))
	for _, c := range columns {
		names[strings.ToLower(c.Name)] = true
	}
	for _, candidate := range ownerColumnCandidates {
		if names[candidate] {
			return candidate
		}
	}
	return ""
}

// ListPolicies returns all RLS policies for a table.
func ListPolicies(ctx context.Context, pool *pgxpool.Pool, schemaName, tableName string) ([]RLSPolicy, error) {
	pool, perr := tenantDDLPool(ctx, pool)
	if perr != nil {
		return nil, perr
	}
	rows, err := pool.Query(ctx,
		`SELECT polname, polcmd, polpermissive,
		        pg_get_expr(polqual, polrelid) AS qual,
		        pg_get_expr(polwithcheck, polrelid) AS with_check
		 FROM pg_policy
		 WHERE polrelid = (
		     SELECT oid FROM pg_class
		     WHERE relname = $1
		       AND relnamespace = (SELECT oid FROM pg_namespace WHERE nspname = $2)
		 )
		 ORDER BY polname`,
		tableName, schemaName,
	)
	if err != nil {
		return nil, fmt.Errorf("query policies: %w", err)
	}
	defer rows.Close()

	cmdMap := map[byte]string{'r': "SELECT", 'a': "INSERT", 'w': "UPDATE", 'd': "DELETE", '*': "ALL"}

	policies := make([]RLSPolicy, 0)
	for rows.Next() {
		var p RLSPolicy
		var cmd byte
		var qual, withCheck *string
		if err := rows.Scan(&p.Name, &cmd, &p.Permissive, &qual, &withCheck); err != nil {
			return nil, fmt.Errorf("scan policy: %w", err)
		}
		p.Command = cmdMap[cmd]
		if p.Command == "" {
			p.Command = "ALL"
		}
		if qual != nil {
			p.Qual = *qual
		}
		if withCheck != nil {
			p.WithCheck = *withCheck
		}
		policies = append(policies, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return policies, nil
}

// ApplyPolicyPreset drops all existing policies and applies a preset.
func ApplyPolicyPreset(ctx context.Context, pool *pgxpool.Pool, schemaName, tableName, preset, userIDColumn string) error {
	if err := refuseSystemTableRLS(tableName); err != nil {
		return err
	}
	pool, perr := tenantDDLPool(ctx, pool)
	if perr != nil {
		return perr
	}
	qt := qualifiedTable(schemaName, tableName)

	// Drop all existing policies first.
	existing, err := ListPolicies(ctx, pool, schemaName, tableName)
	if err != nil {
		return err
	}

	if userIDColumn == "" {
		userIDColumn = "user_id"
	}
	col := quoteIdent(userIDColumn)

	// Every restrictive preset includes a `public.is_service_role() OR ...`
	// branch so platform-admin paths and pre-auth lookups (which legitimately
	// have no end-user context) can still read/write the table. See migration
	// 000038 and internal/db/service.go RunAsService.
	srv := "public.is_service_role()"

	var sqls []string
	switch preset {
	case "owner_access":
		sqls = []string{
			fmt.Sprintf("CREATE POLICY owner_select ON %s FOR SELECT USING (%s OR %s = auth_uid())", qt, srv, col),
			fmt.Sprintf("CREATE POLICY owner_insert ON %s FOR INSERT WITH CHECK (%s OR %s = auth_uid())", qt, srv, col),
			fmt.Sprintf("CREATE POLICY owner_update ON %s FOR UPDATE USING (%s OR %s = auth_uid()) WITH CHECK (%s OR %s = auth_uid())", qt, srv, col, srv, col),
			fmt.Sprintf("CREATE POLICY owner_delete ON %s FOR DELETE USING (%s OR %s = auth_uid())", qt, srv, col),
		}
	case "public_read_owner_write":
		sqls = []string{
			fmt.Sprintf("CREATE POLICY public_select ON %s FOR SELECT USING (true)", qt),
			fmt.Sprintf("CREATE POLICY owner_insert ON %s FOR INSERT WITH CHECK (%s OR %s = auth_uid())", qt, srv, col),
			fmt.Sprintf("CREATE POLICY owner_update ON %s FOR UPDATE USING (%s OR %s = auth_uid()) WITH CHECK (%s OR %s = auth_uid())", qt, srv, col, srv, col),
			fmt.Sprintf("CREATE POLICY owner_delete ON %s FOR DELETE USING (%s OR %s = auth_uid())", qt, srv, col),
		}
	case "authenticated_read_owner_write":
		sqls = []string{
			fmt.Sprintf("CREATE POLICY auth_select ON %s FOR SELECT USING (%s OR auth_role() = 'authenticated')", qt, srv),
			fmt.Sprintf("CREATE POLICY owner_insert ON %s FOR INSERT WITH CHECK (%s OR %s = auth_uid())", qt, srv, col),
			fmt.Sprintf("CREATE POLICY owner_update ON %s FOR UPDATE USING (%s OR %s = auth_uid()) WITH CHECK (%s OR %s = auth_uid())", qt, srv, col, srv, col),
			fmt.Sprintf("CREATE POLICY owner_delete ON %s FOR DELETE USING (%s OR %s = auth_uid())", qt, srv, col),
		}
	case "full_access":
		sqls = []string{
			fmt.Sprintf("CREATE POLICY allow_all ON %s FOR ALL USING (true)", qt),
		}
	case "read_only":
		// Public callers can SELECT; only the secret key can
		// INSERT/UPDATE/DELETE. The previous version omitted the
		// service-write policy and left the table effectively frozen
		// (no one could write, including our own backend). Customer-
		// reported (#TBD): "we picked read_only expecting anon reads
		// + secret writes, but our secret-key backend also got denied".
		// Policies OR together (permissive), so the SELECT branch of
		// FOR ALL is a no-op when a broader FOR SELECT USING (true)
		// exists — safe to keep both.
		sqls = []string{
			fmt.Sprintf("CREATE POLICY read_only_public_read ON %s FOR SELECT USING (true)", qt),
			fmt.Sprintf("CREATE POLICY read_only_service_ops ON %s FOR ALL USING (%s)", qt, srv),
		}
	case "service_only":
		// Locks the table down to the secret key only. Anon (public
		// key) callers are denied every operation; the secret key
		// bypasses via is_service_role(). Intended for tables your
		// own backend touches via the service key exclusively — e.g.
		// admin lookup tables migrated from another auth provider,
		// or PII tables that should never be reachable from the
		// browser SDK regardless of end-user auth state.
		sqls = []string{
			fmt.Sprintf("CREATE POLICY service_only ON %s FOR ALL USING (%s)", qt, srv),
		}
	default:
		return fmt.Errorf("unknown policy preset: %s", preset)
	}

	if err := runDDL(ctx, pool, schemaName, func(tx pgx.Tx) error {
		// Tenant-local search_path so auth_uid() / auth_role() resolve in
		// the tenant schema. SET LOCAL auto-resets on commit.
		if _, err := tx.Exec(ctx, "SET LOCAL search_path TO "+TenantSearchPath(schemaName, true)); err != nil {
			return fmt.Errorf("set search_path: %w", err)
		}
		for _, p := range existing {
			dropSQL := fmt.Sprintf("DROP POLICY %s ON %s", quoteIdent(p.Name), qt)
			if _, err := tx.Exec(ctx, dropSQL); err != nil {
				slog.Warn("failed to drop policy", "policy", p.Name, "error", err)
			}
		}
		for _, sql := range sqls {
			if _, err := tx.Exec(ctx, sql); err != nil {
				return fmt.Errorf("apply policy: %w", err)
			}
		}
		return nil
	}); err != nil {
		return err
	}

	slog.Info("RLS policy preset applied", "schema", schemaName, "table", tableName, "preset", preset)
	return nil
}

// CreateCustomPolicy creates a single custom RLS policy.
func CreateCustomPolicy(ctx context.Context, pool *pgxpool.Pool, schemaName, tableName, policyName, command, usingExpr, withCheckExpr string) error {
	if err := refuseSystemTableRLS(tableName); err != nil {
		return err
	}
	pool, perr := tenantDDLPool(ctx, pool)
	if perr != nil {
		return perr
	}
	qt := qualifiedTable(schemaName, tableName)

	if !validIdentRe.MatchString(policyName) {
		return refusedf("invalid policy name (use letters, digits, underscores)")
	}

	validCmds := map[string]bool{"SELECT": true, "INSERT": true, "UPDATE": true, "DELETE": true, "ALL": true}
	command = strings.ToUpper(command)
	if !validCmds[command] {
		return refusedf("command must be SELECT, INSERT, UPDATE, DELETE, or ALL")
	}

	sql := fmt.Sprintf("CREATE POLICY %s ON %s FOR %s", quoteIdent(policyName), qt, command)
	if usingExpr != "" {
		sql += fmt.Sprintf(" USING (%s)", usingExpr)
	}
	if withCheckExpr != "" {
		sql += fmt.Sprintf(" WITH CHECK (%s)", withCheckExpr)
	}

	if err := runDDL(ctx, pool, schemaName, func(tx pgx.Tx) error {
		// Tenant-local search_path so auth_uid() / auth_role() resolve.
		if _, err := tx.Exec(ctx, "SET LOCAL search_path TO "+TenantSearchPath(schemaName, true)); err != nil {
			return fmt.Errorf("set search_path: %w", err)
		}
		if _, err := tx.Exec(ctx, sql); err != nil {
			return fmt.Errorf("create policy: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	slog.Info("custom RLS policy created", "schema", schemaName, "table", tableName, "policy", policyName)
	return nil
}

// DropPolicy drops an RLS policy by name.
func DropPolicy(ctx context.Context, pool *pgxpool.Pool, schemaName, tableName, policyName string) error {
	if err := refuseSystemTableRLS(tableName); err != nil {
		return err
	}
	pool, perr := tenantDDLPool(ctx, pool)
	if perr != nil {
		return perr
	}
	qt := qualifiedTable(schemaName, tableName)
	sql := fmt.Sprintf("DROP POLICY IF EXISTS %s ON %s", quoteIdent(policyName), qt)
	return runDDL(ctx, pool, schemaName, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, sql); err != nil {
			return fmt.Errorf("drop policy: %w", err)
		}
		return nil
	})
}

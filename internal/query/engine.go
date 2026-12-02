package query

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/eurobase/euroback/internal/db"
	"github.com/eurobase/euroback/internal/realtime"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrTenantLoginUnavailable is returned by a TenantLoginRunner when a
// per-project login can't be opened (not configured, a Team project's
// dedicated database not serving, a routing or connect failure). Handlers
// map it to 503 — never a fall-through to a shared platform login, which is
// the cross-tenant surface this whole path exists to close.
var ErrTenantLoginUnavailable = errors.New("the project's database login is not available right now")

// TenantLoginRunner runs customer SQL on a per-project database login (the
// project's own `<schema>_func` role) instead of a shared platform pool,
// closing the cross-tenant surface where customer SQL on a shared login
// could pivot between tenant schemas. The gateway supplies an implementation
// backed by internal/tenantconn + the gateway PgBouncer pooler; when the
// engine has none (dev without FUNC_PASSWORD_SECRET, or the feature flag
// off) the SDK paths fall back to the pool as before.
//
// Run resolves the project from ctx, opens a transaction on its login
// (read-only when readOnly), runs setup (search_path / RLS / timeout) then
// fn, and commits. A login that can't be opened returns
// ErrTenantLoginUnavailable (wrapped).
type TenantLoginRunner interface {
	Run(ctx context.Context, schema string, readOnly bool, setup, fn func(context.Context, pgx.Tx) error) error
}

// PoolResolver picks the pool to use for a given request context.
// Returning nil means "use the engine's shared pool" — a convenient
// signal for cache misses / dedicated-DB-not-applicable so the
// caller (gateway wire-up) doesn't have to fabricate a shared-pool
// reference at closure-construction time.
//
// Introduced with Team-tier M2.5. Free/Pro projects always return
// nil (no dedicated instance) so the engine transparently uses the
// shared pool. Team+ projects with a live project_databases row
// return the cached per-project pool.
//
// This is a func type rather than a package import to keep the
// query package free of auth / dbprovider imports (both of which
// already transitively depend on query).
type PoolResolver func(ctx context.Context) *pgxpool.Pool

// QueryEngine translates REST API calls into parameterized PostgreSQL queries.
type QueryEngine struct {
	pool     *pgxpool.Pool
	resolver PoolResolver
	login    TenantLoginRunner
	// ddlLogin, when set (PLATFORM_DDL_LOGIN), runs console/platform SQL on
	// the tenant's own `<schema>_ddl` login on the shared cluster instead of
	// SET LOCAL ROLE eurobase_migrator. Dedicated (Team) traffic is unaffected.
	ddlLogin TenantLoginRunner
	// catalog, when set, answers this engine's catalog lookups (table,
	// column, relation and function checks) on the shared cluster
	// instead of pool. The SDK engine's pool is eurobase_gateway, which
	// also runs tenant-defined code (policies, triggers, rpc) and so must
	// not need catalog access; the developer pool does.
	catalog *pgxpool.Pool
}

// NewQueryEngine creates a new QueryEngine backed by the given connection pool.
func NewQueryEngine(pool *pgxpool.Pool) *QueryEngine {
	return &QueryEngine{pool: pool}
}

// WithCatalogPool sets the pool used for catalog lookups on the shared
// cluster (nil keeps the engine's own pool). A Team project's lookups
// still go to its dedicated pool.
func (e *QueryEngine) WithCatalogPool(p *pgxpool.Pool) *QueryEngine {
	e.catalog = p
	return e
}

// catalogPool returns the pool for catalog lookups: the project's
// dedicated pool when the resolver has one, else the catalog pool, else
// the engine's own pool.
func (e *QueryEngine) catalogPool(ctx context.Context) *pgxpool.Pool {
	if e.resolver != nil {
		if p := e.resolver(ctx); p != nil {
			return p
		}
	}
	if e.catalog != nil {
		return e.catalog
	}
	return e.pool
}

// WithPoolResolver attaches a per-project pool resolver so tenant
// traffic can route to a project's dedicated managed-PG instance
// (Team-tier and above). Nil-safe — a QueryEngine constructed
// without a resolver behaves as before (shared pool only).
func (e *QueryEngine) WithPoolResolver(r PoolResolver) *QueryEngine {
	e.resolver = r
	return e
}

// WithTenantLogin attaches a per-project-login runner so SDK customer SQL
// (/v1/db/sql and RPC) executes as the project's own `<schema>_func` role
// instead of the shared gateway pool. Nil-safe — without it the SDK paths
// behave as before (shared pool / dedicated runtime pool via the resolver).
func (e *QueryEngine) WithTenantLogin(r TenantLoginRunner) *QueryEngine {
	e.login = r
	return e
}

// WithDDLLogin attaches the platform `_ddl` login runner (step 6d, behind
// PLATFORM_DDL_LOGIN). Nil keeps the SET-LOCAL-ROLE-migrator path.
func (e *QueryEngine) WithDDLLogin(r TenantLoginRunner) *QueryEngine {
	e.ddlLogin = r
	return e
}

// dedicated reports whether the request routes to a dedicated (Team)
// instance — i.e. the pool resolver returns a pool. The `_ddl` login only
// serves the shared cluster, so it is skipped when this is true.
func (e *QueryEngine) dedicated(ctx context.Context) bool {
	return e.resolver != nil && e.resolver(ctx) != nil
}

// useDDLLogin reports whether shared-cluster console/platform traffic should
// run on the `_ddl` login instead of SET LOCAL ROLE eurobase_migrator.
func (e *QueryEngine) useDDLLogin(ctx context.Context) bool {
	return e.ddlLogin != nil && DeveloperRoleFromContext(ctx) && !e.dedicated(ctx)
}

// resolvePool returns the dedicated-instance pool if the resolver
// picks one for this ctx, else the shared pool. Callers never have
// to branch — they get a usable *pgxpool.Pool every time.
func (e *QueryEngine) resolvePool(ctx context.Context) *pgxpool.Pool {
	if e.resolver == nil {
		return e.pool
	}
	if p := e.resolver(ctx); p != nil {
		return p
	}
	return e.pool
}

// applyRLSContext sets the three app.end_user_* GUCs on the provided tx
// based on the request context. Secret keys get role='service' (bypasses
// RLS via the is_service_role() branch in policies). End-user JWTs get
// role='authenticated' + id + email. Anonymous public-key requests get
// role='anon'. Must be called on an open transaction BEFORE any tenant-
// schema query so policies see the right values.
func (e *QueryEngine) applyRLSContext(ctx context.Context, tx pgx.Tx) error {
	return applyRLSContextTx(ctx, tx)
}

// applyRLSContextTx sets the per-request RLS identity GUCs (service / anon /
// authenticated end user) on an open tx. Package-level so runDDL (step 6d)
// can use it too.
func applyRLSContextTx(ctx context.Context, tx pgx.Tx) error {
	keyType := KeyTypeFromContext(ctx)
	endUserID := EndUserIDFromContext(ctx)

	switch {
	case keyType == "secret":
		if _, err := tx.Exec(ctx, "SELECT set_config('app.end_user_role', 'service', true)"); err != nil {
			return fmt.Errorf("set service role: %w", err)
		}
	case endUserID == "":
		if _, err := tx.Exec(ctx, "SELECT set_config('app.end_user_role', 'anon', true)"); err != nil {
			return fmt.Errorf("set anon role: %w", err)
		}
	default:
		if _, err := tx.Exec(ctx, "SELECT set_config('app.end_user_id', $1, true)", endUserID); err != nil {
			return fmt.Errorf("set end_user_id: %w", err)
		}
		if _, err := tx.Exec(ctx, "SELECT set_config('app.end_user_role', 'authenticated', true)"); err != nil {
			return fmt.Errorf("set end_user_role: %w", err)
		}
		// app.end_user_email is no longer set — auth.email() and
		// auth_email() now look up live from <schema>.users in
		// migration 000052 (closes #55). The end-user email on the
		// context is still used elsewhere (audit, logging) so the
		// EndUserEmailFromContext getter stays.
	}
	return nil
}

// WithTenantTx runs fn inside a transaction with search_path set to the
// tenant schema AND the end-user RLS context applied. Every tenant-schema
// query on the gateway must go through this wrapper so RLS policies can
// filter by the caller (service / anon / authenticated user).
//
// If DeveloperRoleFromContext(ctx) is true AND we're on the shared
// pool, the tx runs `SET LOCAL ROLE eurobase_migrator` so DDL on
// tenant schemas works against migrator-owned tables. On a routed
// (dedicated) pool the SET ROLE is skipped: the resolver already
// picked the correct role at connection time (owner for console,
// gateway for SDK), and the dedicated instance deliberately has no
// eurobase_migrator role (see dedicated_bootstrap.sql). Attempting
// SET LOCAL ROLE eurobase_migrator on the dedicated pool would fail
// with 42704 role-does-not-exist.
func (e *QueryEngine) WithTenantTx(ctx context.Context, schemaName string, fn func(tx pgx.Tx) error) error {
	// Project code runs in here (RLS policy functions, triggers, RPC
	// bodies): on the shared cluster it may not change the database's
	// extensions (WithExtensionCheck). A dedicated (Team) database is the
	// customer's own, so the check is skipped there.
	// The check's first read goes out with the transaction's search_path
	// (one round trip, in setup); the second after fn.
	dedicated := TenantPoolFromContext(ctx) != nil || HasDedicatedDBFromContext(ctx)
	var chk *db.ExtensionCheck
	checkKey := func(key string) string {
		if dedicated {
			return ""
		}
		return key
	}
	checked := func(ctx context.Context, tx pgx.Tx) error {
		// Fail closed: on the shared cluster the setup must have started
		// the check (a skipped check is a non-nil, inactive one).
		if !dedicated && chk == nil {
			return errors.New("extension check not started")
		}
		if err := fn(tx); err != nil {
			return err
		}
		return FinishExtensionCheck(ctx, tx, chk)
	}
	// SDK data-API customer code (RLS policies, triggers, defaults, and the
	// row read/write itself) runs on the project's own `<schema>_func` login
	// when one is configured — the step-5 remediation. Console/platform
	// traffic (DeveloperRole) keeps the pool path: it runs as migrator for
	// DDL, and a dedicated instance has no eurobase_migrator role. search_path
	// (schema, public), RLS identity and no statement_timeout match the pool
	// path below exactly.
	if e.login != nil && !DeveloperRoleFromContext(ctx) {
		return e.login.Run(ctx, schemaName, false, e.sdkSetupChecked(schemaName, true, "", checkKey("func:"+schemaName), &chk), checked)
	}
	// Console/platform traffic on the shared cluster: run as the tenant's
	// own `_ddl` login (service identity) instead of SET LOCAL ROLE
	// eurobase_migrator, when PLATFORM_DDL_LOGIN is on. Same setup as the
	// pool path (search_path schema+public, service RLS context).
	if e.useDDLLogin(ctx) {
		return e.ddlLogin.Run(ctx, schemaName, false, e.sdkSetupChecked(schemaName, true, "", checkKey("ddl:"+schemaName), &chk), checked)
	}
	pool, routed := e.pickPool(ctx)
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire connection: %w", err)
	}
	// Tenant queries can run customer code (RPC bodies, triggers), which
	// may leave session state behind: reset before the connection goes
	// back to the shared pool (runs after the deferred rollback below).
	defer releaseClean(conn, pool)
	tx, err := conn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	if err := applyDeveloperRole(ctx, tx, routed); err != nil {
		return err
	}

	poolKey := "pool:gateway"
	if routed {
		poolKey = "pool:dedicated"
	} else if DeveloperRoleFromContext(ctx) {
		poolKey = "pool:developer"
	}
	if err := setSearchPath(ctx, tx, fmt.Sprintf("SET LOCAL search_path TO %s, public", quoteIdent(schemaName)), checkKey(poolKey), &chk); err != nil {
		return err
	}

	if err := e.applyRLSContext(ctx, tx); err != nil {
		return err
	}

	if err := checked(ctx, tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// pickPool returns (pool, routed). routed=true means the resolver
// returned a dedicated-instance pool for this ctx; callers that care
// about "am I on the shared pool" use this signal to skip work that
// is meaningful only against shared (SET LOCAL ROLE, currently).
func (e *QueryEngine) pickPool(ctx context.Context) (*pgxpool.Pool, bool) {
	if e.resolver != nil {
		if p := e.resolver(ctx); p != nil {
			return p, true
		}
	}
	return e.pool, false
}

// applyDeveloperRole runs `SET LOCAL ROLE eurobase_migrator` if the
// request context carries the developer-role flag AND we're on the
// shared pool. On a routed pool the connection role is already the
// intended one (owner for console, gateway for SDK) and the
// eurobase_migrator role does not exist there — see WithTenantTx.
func applyDeveloperRole(ctx context.Context, tx pgx.Tx, routedPool bool) error {
	if !DeveloperRoleFromContext(ctx) || routedPool {
		return nil
	}
	if _, err := tx.Exec(ctx, "SET LOCAL ROLE eurobase_migrator"); err != nil {
		return fmt.Errorf("set role eurobase_migrator: %w", err)
	}
	return nil
}

// ResolvedRelation holds the resolved foreign key information for a relation.
type ResolvedRelation struct {
	Table            string   // related table name
	Columns          []string // columns to select
	ForeignKey       string   // FK column on the main table
	ReferencedColumn string   // referenced column on the related table (typically "id")
}

// validAggregates lists the supported aggregate function names.
var validAggregates = map[string]bool{
	"count": true,
	"sum":   true,
	"avg":   true,
	"min":   true,
	"max":   true,
}

// AggregateQuery builds and executes a parameterized aggregate query.
// Returns the aggregate result value and any error.
func (e *QueryEngine) AggregateQuery(ctx context.Context, schemaName, tableName string, params QueryParams) (interface{}, error) {
	if err := checkInternalTableRead(ctx, tableName); err != nil {
		return nil, err
	}
	// Validate table exists.
	if err := ValidateTable(ctx, e.catalogPool(ctx), schemaName, tableName); err != nil {
		return nil, err
	}

	// Parse and validate the aggregate.
	aggFunc := params.Aggregate
	var aggCol string
	if idx := strings.Index(aggFunc, ":"); idx >= 0 {
		aggFunc = params.Aggregate[:idx]
		aggCol = params.Aggregate[idx+1:]
	}
	aggFunc = strings.ToLower(aggFunc)

	if !validAggregates[aggFunc] {
		return nil, fmt.Errorf("unsupported aggregate function: %q", aggFunc)
	}

	// Validate the aggregate column exists (if not count).
	if aggCol != "" {
		if err := ValidateColumns(ctx, e.catalogPool(ctx), schemaName, tableName, []string{aggCol}); err != nil {
			return nil, err
		}
		if err := checkDeniedColumns(ctx, tableName, []string{aggCol}); err != nil {
			return nil, err
		}
	}

	// Validate filter columns.
	filterCols := make([]string, 0, len(params.Filters))
	for _, f := range params.Filters {
		filterCols = append(filterCols, f.Column)
	}
	if len(filterCols) > 0 {
		if err := ValidateColumns(ctx, e.catalogPool(ctx), schemaName, tableName, filterCols); err != nil {
			return nil, err
		}
	}
	if err := checkDeniedColumns(ctx, tableName, filterCols); err != nil {
		return nil, err
	}

	sql, args, _ := buildAggregateQuery(schemaName, tableName, params.Aggregate, params)
	slog.Debug("executing aggregate query", "sql", sql, "args_count", len(args))

	var result interface{}
	err := e.WithTenantTx(ctx, schemaName, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, sql, args...).Scan(&result)
	})
	if err != nil {
		return nil, fmt.Errorf("execute aggregate: %w", err)
	}

	return normalizeValue(result), nil
}

// resolveRelations reads the catalog to find FK columns linking
// the main table to each related table.
func (e *QueryEngine) resolveRelations(ctx context.Context, schemaName, tableName string, relations []Relation) ([]ResolvedRelation, error) {
	resolved := make([]ResolvedRelation, 0, len(relations))

	for _, rel := range relations {
		if err := checkInternalTableRead(ctx, rel.Table); err != nil {
			return nil, err
		}
		// Validate the related table exists.
		if err := ValidateTable(ctx, e.catalogPool(ctx), schemaName, rel.Table); err != nil {
			return nil, fmt.Errorf("relation %q: %w", rel.Table, err)
		}

		// Validate the related table columns (unless "*").
		if len(rel.Columns) > 0 && !(len(rel.Columns) == 1 && rel.Columns[0] == "*") {
			if err := ValidateColumns(ctx, e.catalogPool(ctx), schemaName, rel.Table, rel.Columns); err != nil {
				return nil, fmt.Errorf("relation %q: %w", rel.Table, err)
			}
		}
		// Reject embedding sensitive columns of a system table (incl.
		// the `table(*)` row_to_json form, which can't be stripped).
		if err := checkDeniedRelation(ctx, rel.Table, rel.Columns); err != nil {
			return nil, fmt.Errorf("relation %q: %w", rel.Table, err)
		}

		// Find FK from main table to related table. Read from pg_constraint,
		// not information_schema: constraint_column_usage lists a referenced
		// table only to a role that owns it, so the answer depended on which
		// pool asked. Single-column keys only (the embed joins on one column).
		var fkCol, refCol string
		err := e.catalogPool(ctx).QueryRow(ctx,
			`SELECT a.attname, ra.attname
			   FROM pg_catalog.pg_constraint c
			   JOIN pg_catalog.pg_class t      ON t.oid = c.conrelid
			   JOIN pg_catalog.pg_namespace n  ON n.oid = t.relnamespace
			   JOIN pg_catalog.pg_class rt     ON rt.oid = c.confrelid
			   JOIN pg_catalog.pg_attribute a  ON a.attrelid = c.conrelid AND a.attnum = c.conkey[1]
			   JOIN pg_catalog.pg_attribute ra ON ra.attrelid = c.confrelid AND ra.attnum = c.confkey[1]
			  WHERE c.contype = 'f' AND cardinality(c.conkey) = 1
			    AND n.nspname = $1 AND t.relname = $2
			    AND rt.relnamespace = n.oid AND rt.relname = $3
			  ORDER BY c.conname
			  LIMIT 1`,
			schemaName, tableName, rel.Table,
		).Scan(&fkCol, &refCol)
		if err != nil {
			return nil, fmt.Errorf("no foreign key found from %q to %q: %w", tableName, rel.Table, err)
		}

		resolved = append(resolved, ResolvedRelation{
			Table:            rel.Table,
			Columns:          rel.Columns,
			ForeignKey:       fkCol,
			ReferencedColumn: refCol,
		})
	}

	return resolved, nil
}

// SelectRows builds and executes a parameterized SELECT query.
// It validates the table and columns against pg_catalog before executing.
// Returns the result rows, total count, and any error.
func (e *QueryEngine) SelectRows(ctx context.Context, schemaName, tableName string, params QueryParams) ([]map[string]interface{}, int, error) {
	if err := checkInternalTableRead(ctx, tableName); err != nil {
		return nil, 0, err
	}
	// Validate table exists.
	if err := ValidateTable(ctx, e.catalogPool(ctx), schemaName, tableName); err != nil {
		return nil, 0, err
	}

	// Validate selected columns (skip "*" which means all columns).
	if len(params.Select) > 0 {
		colsToValidate := make([]string, 0, len(params.Select))
		for _, c := range params.Select {
			if c != "*" {
				colsToValidate = append(colsToValidate, c)
			}
		}
		if len(colsToValidate) > 0 {
			if err := ValidateColumns(ctx, e.catalogPool(ctx), schemaName, tableName, colsToValidate); err != nil {
				return nil, 0, err
			}
		}
	}
	if err := checkDeniedColumns(ctx, tableName, params.Select); err != nil {
		return nil, 0, err
	}

	// Validate filter columns.
	filterCols := make([]string, 0, len(params.Filters))
	for _, f := range params.Filters {
		filterCols = append(filterCols, f.Column)
	}
	if len(filterCols) > 0 {
		if err := ValidateColumns(ctx, e.catalogPool(ctx), schemaName, tableName, filterCols); err != nil {
			return nil, 0, err
		}
	}
	if err := checkDeniedColumns(ctx, tableName, filterCols); err != nil {
		return nil, 0, err
	}

	// Validate order columns.
	orderCols := make([]string, 0, len(params.OrderBy))
	for _, o := range params.OrderBy {
		orderCols = append(orderCols, o.Column)
	}
	if len(orderCols) > 0 {
		if err := ValidateColumns(ctx, e.catalogPool(ctx), schemaName, tableName, orderCols); err != nil {
			return nil, 0, err
		}
	}
	if err := checkDeniedColumns(ctx, tableName, orderCols); err != nil {
		return nil, 0, err
	}

	// Enforce max limit.
	if params.Limit > 1000 {
		params.Limit = 1000
	}

	var results []map[string]interface{}
	var totalCount int

	err := e.WithTenantTx(ctx, schemaName, func(tx pgx.Tx) error {
		// If relations are requested, resolve FKs and build a JOIN query.
		if len(params.Relations) > 0 {
			resolvedRels, err := e.resolveRelations(ctx, schemaName, tableName, params.Relations)
			if err != nil {
				return err
			}

			selectSQL, selectArgs := buildRelationQuery(schemaName, tableName, params, resolvedRels)
			slog.Debug("executing relation select query", "sql", selectSQL, "args_count", len(selectArgs))

			countSQL, countArgs := buildCountQuery(schemaName, tableName, params)

			rows, err := tx.Query(ctx, selectSQL, selectArgs...)
			if err != nil {
				return fmt.Errorf("execute select: %w", err)
			}
			defer rows.Close()

			rawResults, err := scanRows(rows)
			if err != nil {
				return err
			}
			// Nest related columns into sub-objects.
			results = nestRelationColumns(rawResults, resolvedRels)

			if err := tx.QueryRow(ctx, countSQL, countArgs...).Scan(&totalCount); err != nil {
				return fmt.Errorf("execute count: %w", err)
			}
			return nil
		}

		selectSQL, selectArgs := buildSelectQuery(schemaName, tableName, params)
		slog.Debug("executing select query", "sql", selectSQL, "args_count", len(selectArgs))
		countSQL, countArgs := buildCountQuery(schemaName, tableName, params)

		rows, err := tx.Query(ctx, selectSQL, selectArgs...)
		if err != nil {
			return fmt.Errorf("execute select: %w", err)
		}
		defer rows.Close()

		results, err = scanRows(rows)
		if err != nil {
			return err
		}

		if err := tx.QueryRow(ctx, countSQL, countArgs...).Scan(&totalCount); err != nil {
			return fmt.Errorf("execute count: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	// Catch-all: scrub sensitive system-table columns that `select=*`
	// or an omitted select would otherwise return unnamed.
	stripDeniedColumns(ctx, tableName, results)
	return results, totalCount, nil
}

// nestRelationColumns transforms flat scan results with "_rel_" prefixed columns
// into nested sub-objects for each relation.
func nestRelationColumns(rows []map[string]interface{}, relations []ResolvedRelation) []map[string]interface{} {
	results := make([]map[string]interface{}, len(rows))

	for i, row := range rows {
		result := make(map[string]interface{})

		// Copy non-relation columns.
		for k, v := range row {
			if strings.HasPrefix(k, "_rel_") {
				continue
			}
			result[k] = v
		}

		// Build nested objects for each relation.
		for _, rel := range relations {
			jsonKey := "_rel_" + rel.Table
			if v, ok := row[jsonKey]; ok {
				// row_to_json result — already a JSON object.
				result[rel.Table] = v
				continue
			}

			// Individual aliased columns.
			nested := make(map[string]interface{})
			hasValues := false
			prefix := "_rel_" + rel.Table + "_"
			for k, v := range row {
				if strings.HasPrefix(k, prefix) {
					colName := k[len(prefix):]
					nested[colName] = v
					if v != nil {
						hasValues = true
					}
				}
			}
			if hasValues {
				result[rel.Table] = nested
			} else if len(nested) > 0 {
				result[rel.Table] = nil
			}
		}

		results[i] = result
	}

	return results
}

// InsertRow builds and executes a parameterized INSERT ... RETURNING * query.
func (e *QueryEngine) InsertRow(ctx context.Context, schemaName, tableName string, data map[string]interface{}) (map[string]interface{}, error) {
	if err := checkPlatformManagedWrite(ctx, tableName); err != nil {
		return nil, err
	}
	if err := checkAuthTableInsert(ctx, tableName); err != nil {
		return nil, err
	}
	// Validate table exists.
	if err := ValidateTable(ctx, e.catalogPool(ctx), schemaName, tableName); err != nil {
		return nil, err
	}

	var sql string
	var args []interface{}

	if len(data) == 0 {
		// All columns have defaults — use DEFAULT VALUES.
		qt := qualifiedTable(schemaName, tableName)
		sql = fmt.Sprintf("INSERT INTO %s DEFAULT VALUES RETURNING *", qt)
	} else {
		// Validate columns.
		cols := make([]string, 0, len(data))
		for k := range data {
			cols = append(cols, k)
		}
		if err := ValidateColumns(ctx, e.catalogPool(ctx), schemaName, tableName, cols); err != nil {
			return nil, err
		}
		if err := checkDeniedColumns(ctx, tableName, cols); err != nil {
			return nil, err
		}
		sql, args = buildInsertQuery(schemaName, tableName, data)
	}

	slog.Debug("executing insert query", "sql", sql, "args_count", len(args))

	var result map[string]interface{}
	err := e.WithTenantTx(ctx, schemaName, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, sql, args...)
		if err != nil {
			return fmt.Errorf("execute insert: %w", err)
		}
		defer rows.Close()

		results, err := scanRows(rows)
		if err != nil {
			return err
		}
		if len(results) == 0 {
			return fmt.Errorf("insert returned no rows")
		}
		result = results[0]
		return nil
	})
	if err != nil {
		return nil, err
	}
	// RETURNING * would otherwise echo sensitive system-table columns.
	stripDeniedColumns(ctx, tableName, []map[string]interface{}{result})
	return result, nil
}

// UpdateRow builds and executes a parameterized UPDATE ... WHERE id = $1 RETURNING *.
func (e *QueryEngine) UpdateRow(ctx context.Context, schemaName, tableName, rowID string, data map[string]interface{}) (map[string]interface{}, error) {
	if err := checkPlatformManagedWrite(ctx, tableName); err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("no data provided for update")
	}

	// Validate table exists.
	if err := ValidateTable(ctx, e.catalogPool(ctx), schemaName, tableName); err != nil {
		return nil, err
	}

	// Validate columns.
	cols := make([]string, 0, len(data))
	for k := range data {
		cols = append(cols, k)
	}
	if err := ValidateColumns(ctx, e.catalogPool(ctx), schemaName, tableName, cols); err != nil {
		return nil, err
	}
	if err := checkDeniedColumns(ctx, tableName, cols); err != nil {
		return nil, err
	}
	if err := checkAuthTableUpdate(ctx, tableName, cols); err != nil {
		return nil, err
	}

	sql, args := buildUpdateQuery(schemaName, tableName, rowID, data)
	slog.Debug("executing update query", "sql", sql, "args_count", len(args))

	var result map[string]interface{}
	err := e.WithTenantTx(ctx, schemaName, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, sql, args...)
		if err != nil {
			return fmt.Errorf("execute update: %w", err)
		}
		defer rows.Close()

		results, err := scanRows(rows)
		if err != nil {
			return err
		}
		if len(results) == 0 {
			return fmt.Errorf("row not found: %s", rowID)
		}
		result = results[0]
		return nil
	})
	if err != nil {
		return nil, err
	}
	// RETURNING * would otherwise echo sensitive system-table columns.
	stripDeniedColumns(ctx, tableName, []map[string]interface{}{result})
	return result, nil
}

// DeleteRow builds and executes a parameterized DELETE WHERE id = $1.
// It returns the deleted row's key: "id" plus the realtime owner columns
// the table has (realtime.OwnerColumns, NULLs left out), so the delete
// event can be delivered to the row's owner. No other row data.
func (e *QueryEngine) DeleteRow(ctx context.Context, schemaName, tableName, rowID string) (map[string]interface{}, error) {
	if err := checkPlatformManagedWrite(ctx, tableName); err != nil {
		return nil, err
	}
	// Validate table exists.
	if err := ValidateTable(ctx, e.catalogPool(ctx), schemaName, tableName); err != nil {
		return nil, err
	}
	ownerCols, err := tableOwnerColumns(ctx, e.catalogPool(ctx), schemaName, tableName)
	if err != nil {
		return nil, err
	}

	sql, args := buildDeleteQuery(schemaName, tableName, rowID, ownerCols)
	slog.Debug("executing delete query", "sql", sql, "args_count", len(args))

	var deleted []map[string]interface{}
	err = e.WithTenantTx(ctx, schemaName, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, sql, args...)
		if err != nil {
			return fmt.Errorf("execute delete: %w", err)
		}
		deleted, err = collectDeletedKeys(rows, ownerCols)
		if err != nil {
			return fmt.Errorf("execute delete: %w", err)
		}
		if len(deleted) == 0 {
			return fmt.Errorf("row not found: %s", rowID)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return deleted[0], nil
}

// DeleteRows deletes multiple rows by ID using ANY($1).
// Returns the keys of the rows actually deleted ("id" as text plus the
// owner columns, as DeleteRow), so callers report deletes only for rows
// that existed.
func (e *QueryEngine) DeleteRows(ctx context.Context, schemaName, tableName string, ids []string) ([]map[string]interface{}, error) {
	if err := checkPlatformManagedWrite(ctx, tableName); err != nil {
		return nil, err
	}
	if err := ValidateTable(ctx, e.catalogPool(ctx), schemaName, tableName); err != nil {
		return nil, err
	}
	ownerCols, err := tableOwnerColumns(ctx, e.catalogPool(ctx), schemaName, tableName)
	if err != nil {
		return nil, err
	}

	qt := qualifiedTable(schemaName, tableName)
	sql := fmt.Sprintf("DELETE FROM %s WHERE %s = ANY($1) RETURNING %s", qt, quoteIdent("id"), deleteReturning(ownerCols))
	slog.Debug("executing bulk delete", "sql", sql, "id_count", len(ids))

	var deleted []map[string]interface{}
	err = e.WithTenantTx(ctx, schemaName, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, sql, ids)
		if err != nil {
			return fmt.Errorf("execute bulk delete: %w", err)
		}
		deleted, err = collectDeletedKeys(rows, ownerCols)
		if err != nil {
			return fmt.Errorf("execute bulk delete: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return deleted, nil
}

// tableOwnerColumns returns the realtime owner columns (realtime.OwnerColumns)
// that the table has, in realtime's priority order.
func tableOwnerColumns(ctx context.Context, pool *pgxpool.Pool, schemaName, tableName string) ([]string, error) {
	candidates := realtime.OwnerColumns()
	rows, err := pool.Query(ctx,
		`SELECT column_name FROM information_schema.columns
		 WHERE table_schema = $1 AND table_name = $2 AND column_name = ANY($3)`,
		schemaName, tableName, candidates,
	)
	if err != nil {
		return nil, fmt.Errorf("query owner columns: %w", err)
	}
	present, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("query owner columns: %w", err)
	}
	has := make(map[string]bool, len(present))
	for _, c := range present {
		has[c] = true
	}
	out := make([]string, 0, len(present))
	for _, c := range candidates {
		if has[c] {
			out = append(out, c)
		}
	}
	return out, nil
}

// deleteReturning is the RETURNING list of a delete: the primary key and
// the owner columns, all as text.
func deleteReturning(ownerCols []string) string {
	parts := make([]string, 0, 1+len(ownerCols))
	parts = append(parts, quoteIdent("id")+"::text")
	for _, c := range ownerCols {
		parts = append(parts, quoteIdent(c)+"::text")
	}
	return strings.Join(parts, ", ")
}

// collectDeletedKeys reads rows of deleteReturning(ownerCols) into maps
// with "id" and each non-NULL owner column.
func collectDeletedKeys(rows pgx.Rows, ownerCols []string) ([]map[string]interface{}, error) {
	defer rows.Close()
	var out []map[string]interface{}
	for rows.Next() {
		vals := make([]*string, 1+len(ownerCols))
		dest := make([]interface{}, len(vals))
		for i := range vals {
			dest[i] = &vals[i]
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		key := make(map[string]interface{}, len(vals))
		if vals[0] != nil {
			key["id"] = *vals[0]
		}
		for i, c := range ownerCols {
			if v := vals[i+1]; v != nil {
				key[c] = *v
			}
		}
		out = append(out, key)
	}
	return out, rows.Err()
}

// CallFunction calls a PostgreSQL function via SELECT schema.func(args).
func (e *QueryEngine) CallFunction(ctx context.Context, schemaName, funcName string, args map[string]interface{}) (interface{}, error) {
	// Validate function name characters (alphanumeric + underscore only).
	for _, c := range funcName {
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
			return nil, fmt.Errorf("%w: %q", errRPCInvalidName, funcName)
		}
	}

	// Validate the function exists in the schema.
	var exists bool
	err := e.catalogPool(ctx).QueryRow(ctx,
		`SELECT EXISTS (
			SELECT 1 FROM information_schema.routines
			WHERE routine_schema = $1 AND routine_name = $2
		)`,
		schemaName, funcName,
	).Scan(&exists)
	if err != nil {
		return nil, fmt.Errorf("check function existence: %w", err)
	}
	if !exists {
		return nil, fmt.Errorf("%w: %q in schema %q", ErrRPCFunctionNotFound, funcName, schemaName)
	}

	// Build function call: SELECT "schema"."func"($1, $2, ...)
	paramPlaceholders := make([]string, 0, len(args))
	paramValues := make([]interface{}, 0, len(args))
	argIdx := 1
	// Build named parameter calls: func(param_name := $1, ...)
	namedParams := make([]string, 0, len(args))
	for name, val := range args {
		namedParams = append(namedParams, fmt.Sprintf("%s := $%d", quoteIdent(name), argIdx))
		paramValues = append(paramValues, val)
		argIdx++
	}
	_ = paramPlaceholders // unused in named mode

	var sql string
	if len(namedParams) > 0 {
		sql = fmt.Sprintf("SELECT %s.%s(%s)",
			quoteIdent(schemaName),
			quoteIdent(funcName),
			strings.Join(namedParams, ", "),
		)
	} else {
		sql = fmt.Sprintf("SELECT %s.%s()",
			quoteIdent(schemaName),
			quoteIdent(funcName),
		)
	}

	slog.Debug("executing function call", "sql", sql, "args_count", len(paramValues))

	// RPC bodies are customer-defined code — WithTenantTx runs them on the
	// project's own `<schema>_func` login when one is configured (step 4/5),
	// else the pool. No statement_timeout (WithTenantTx sets none), so the
	// flag flip doesn't start capping long-running RPCs. The existence check
	// above stays on the pool: it reads only metadata, not customer code.
	var result interface{}
	err = e.WithTenantTx(ctx, schemaName, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, sql, paramValues...).Scan(&result)
	})
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, nil
		}
		if errors.Is(err, ErrTenantLoginUnavailable) {
			return nil, err
		}
		return nil, fmt.Errorf("execute function: %w", err)
	}

	return result, nil
}

// ExecOptions tunes ExecuteSQLWithOpts. Zero value matches the legacy
// ExecuteSQL(readOnly=false) behaviour (search_path includes public,
// read-write). Set SDKPath=true on the /v1/db/sql SDK endpoint only —
// it drops the `public` fallback from search_path so unqualified
// references can't resolve into `public.*` when the tenant schema has
// no matching name. Setting SDKPath on any other caller is likely to
// break migrator queries that reference RLS helpers (public.is_*) or
// extension functions.
type ExecOptions struct {
	ReadOnly bool
	SDKPath  bool
}

// ExecuteSQL runs a raw SQL query within the tenant's schema context.
// Backward-compatible legacy signature — new callers should use
// ExecuteSQLWithOpts.
func (e *QueryEngine) ExecuteSQL(ctx context.Context, schemaName, rawSQL string, maxRows int, readOnly ...bool) ([]string, []map[string]interface{}, error) {
	isReadOnly := len(readOnly) > 0 && readOnly[0]
	return e.ExecuteSQLWithOpts(ctx, schemaName, rawSQL, maxRows, ExecOptions{ReadOnly: isReadOnly})
}

// ExecuteSQLWithOpts is the options-taking form of ExecuteSQL. Prefer
// this over the legacy variadic ExecuteSQL when the caller has extra
// context (SDK vs platform path). See ExecOptions for the semantics.
func (e *QueryEngine) ExecuteSQLWithOpts(ctx context.Context, schemaName, rawSQL string, maxRows int, opts ExecOptions) ([]string, []map[string]interface{}, error) {
	// Strip trailing semicolon so the query can be wrapped in a subquery.
	rawSQL = strings.TrimSpace(rawSQL)
	rawSQL = strings.TrimRight(rawSQL, ";")
	rawSQL = strings.TrimSpace(rawSQL)

	// SDK customer SQL runs on the project's own `<schema>_func` login (not
	// a shared platform pool) when one is configured — closing the
	// cross-tenant surface. The login resolves shared-cluster vs a Team
	// project's dedicated instance itself, so the pool resolver is bypassed
	// here.
	if opts.SDKPath && e.login != nil {
		var columns []string
		var results []map[string]interface{}
		err := e.login.Run(ctx, schemaName, opts.ReadOnly, e.sdkSetup(schemaName, false, "10s"), func(ctx context.Context, tx pgx.Tx) error {
			var ferr error
			columns, results, ferr = runCustomerSQL(ctx, tx, rawSQL, maxRows)
			return ferr
		})
		if err != nil {
			return nil, nil, err
		}
		return columns, results, nil
	}

	// Platform SQL editor on the shared cluster → the tenant's `_ddl` login
	// (service identity, search_path schema+public) instead of migrator.
	if !opts.SDKPath && e.useDDLLogin(ctx) {
		var columns []string
		var results []map[string]interface{}
		err := e.ddlLogin.Run(ctx, schemaName, opts.ReadOnly, e.sdkSetup(schemaName, true, "10s"), func(ctx context.Context, tx pgx.Tx) error {
			return withOwnerRightsGuard(ctx, tx, schemaName, func() error {
				var ferr error
				columns, results, ferr = runCustomerSQL(ctx, tx, rawSQL, maxRows)
				return ferr
			})
		})
		if err != nil {
			return nil, nil, err
		}
		return columns, results, nil
	}

	pool, routed := e.pickPool(ctx)
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("acquire connection: %w", err)
	}
	// Customer SQL: reset session state before the connection goes back
	// to the shared pool (runs after the deferred tx rollback below).
	defer releaseClean(conn, pool)

	tx, err := conn.Begin(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // read-only tx, rollback is fine

	// Set transaction to read-only for SDK queries.
	if opts.ReadOnly {
		if _, err := tx.Exec(ctx, "SET TRANSACTION READ ONLY"); err != nil {
			return nil, nil, fmt.Errorf("set read only: %w", err)
		}
	}

	// Elevate to migrator role for platform-developer traffic (shared
	// pool only — see WithTenantTx).
	if err := applyDeveloperRole(ctx, tx, routed); err != nil {
		return nil, nil, err
	}

	// Isolate to tenant schema. SDK path drops the `, public` fallback
	// so unqualified references can't resolve into `public.*` when the
	// tenant schema has no matching name — closes the vector where
	// `SELECT * FROM subscriptions` from a tenant's SDK caller would
	// land on `public.subscriptions`. Platform path keeps `, public`
	// because migrator queries legitimately reference RLS helpers and
	// extension functions there.
	searchPath := quoteIdent(schemaName)
	if !opts.SDKPath {
		searchPath += ", public"
	}
	if _, err := tx.Exec(ctx, "SET LOCAL search_path TO "+searchPath); err != nil {
		return nil, nil, fmt.Errorf("set search_path: %w", err)
	}

	// Apply end-user RLS context so tenant policies filter correctly.
	if err := e.applyRLSContext(ctx, tx); err != nil {
		return nil, nil, err
	}

	// Prevent runaway queries.
	if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = '10s'"); err != nil {
		return nil, nil, fmt.Errorf("set statement_timeout: %w", err)
	}

	// Detect if this is a SELECT-like query that returns rows.
	upperSQL := strings.ToUpper(strings.TrimSpace(rawSQL))
	isSelect := strings.HasPrefix(upperSQL, "SELECT") || strings.HasPrefix(upperSQL, "WITH") || strings.HasPrefix(upperSQL, "TABLE")

	if isSelect {
		// SELECT: wrap with LIMIT and return rows.
		wrappedSQL := fmt.Sprintf("SELECT * FROM (%s) AS _eurobase_q LIMIT %d", rawSQL, maxRows)
		if err := pinStringParsing(ctx, tx); err != nil {
			return nil, nil, err
		}
		rows, err := tx.Query(ctx, wrappedSQL)
		if err != nil {
			return nil, nil, fmt.Errorf("execute query: %w", err)
		}
		defer rows.Close()

		fieldDescs := rows.FieldDescriptions()
		columns := make([]string, len(fieldDescs))
		for i, fd := range fieldDescs {
			columns[i] = fd.Name
		}

		results, err := scanRows(rows)
		if err != nil {
			return nil, nil, err
		}

		return columns, results, nil
	}

	// DML/DDL: execute and return affected rows. Developer SQL (not the
	// SDK) may create views: they must apply RLS (withOwnerRightsGuard).
	var tag pgconn.CommandTag
	exec := func() error {
		var xerr error
		tag, xerr = execCustomerStatement(ctx, tx, rawSQL)
		if xerr != nil {
			return fmt.Errorf("execute query: %w", xerr)
		}
		return nil
	}
	if opts.SDKPath {
		err = exec()
	} else {
		err = withOwnerRightsGuard(ctx, tx, schemaName, exec)
	}
	if err != nil {
		return nil, nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, nil, fmt.Errorf("commit: %w", err)
	}

	return []string{"result"}, []map[string]interface{}{
		{"result": fmt.Sprintf("%s (%d rows affected)", tag.String(), tag.RowsAffected())},
	}, nil
}

// sdkSetup returns the per-transaction session setup for SDK customer SQL:
// the tenant search_path (SDK /sql drops the `public` fallback — see
// ExecOptions; RPC keeps it, matching WithTenantTx), the end-user RLS
// context, and (when stmtTimeout != "") a statement-timeout cap. Used by the
// per-project-login path; the pool path inlines the equivalent.
// standard_conforming_strings is pinned by the login runner itself
// (parser-agreement). Each caller passes the timeout its old pool path used:
// "10s" for /v1/db/sql, none for RPC (WithTenantTx set no statement_timeout,
// so flipping the flag must not start capping RPCs that run longer).
func (e *QueryEngine) sdkSetup(schemaName string, includePublic bool, stmtTimeout string) func(context.Context, pgx.Tx) error {
	return e.sdkSetupChecked(schemaName, includePublic, stmtTimeout, "", nil)
}

// setSearchPath runs setPath (constant SQL: a quoted schema name only). With
// a checkKey it also starts the extension check into *chk, in the same round
// trip; without one *chk stays nil (no check: a dedicated database, or a
// caller that doesn't check).
func setSearchPath(ctx context.Context, tx pgx.Tx, setPath, checkKey string, chk **db.ExtensionCheck) error {
	if checkKey == "" || chk == nil {
		if _, err := tx.Exec(ctx, setPath); err != nil {
			return fmt.Errorf("set search_path: %w", err)
		}
		return nil
	}
	c, err := StartExtensionCheck(ctx, tx, checkKey, setPath)
	if err != nil {
		return fmt.Errorf("tx setup: %w", err)
	}
	*chk = c
	return nil
}

// sdkSetupChecked is sdkSetup that, with a checkKey, also starts the
// extension check (stored in *chk; see WithTenantTx).
func (e *QueryEngine) sdkSetupChecked(schemaName string, includePublic bool, stmtTimeout, checkKey string, chk **db.ExtensionCheck) func(context.Context, pgx.Tx) error {
	return func(ctx context.Context, tx pgx.Tx) error {
		searchPath := quoteIdent(schemaName)
		if includePublic {
			searchPath += ", public"
		}
		if err := setSearchPath(ctx, tx, "SET LOCAL search_path TO "+searchPath, checkKey, chk); err != nil {
			return err
		}
		if err := e.applyRLSContext(ctx, tx); err != nil {
			return err
		}
		if stmtTimeout != "" {
			if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = '"+stmtTimeout+"'"); err != nil {
				return fmt.Errorf("set statement_timeout: %w", err)
			}
		}
		return nil
	}
}

// runCustomerSQL executes one customer statement on an already-open tx: a
// LIMIT-wrapped read returning columns+rows for a SELECT-like statement, or
// a one-row "N rows affected" summary for DML/DDL. It never begins or
// commits — the caller owns the transaction (pool path or per-project
// login).
func runCustomerSQL(ctx context.Context, tx pgx.Tx, rawSQL string, maxRows int) ([]string, []map[string]interface{}, error) {
	upperSQL := strings.ToUpper(strings.TrimSpace(rawSQL))
	isSelect := strings.HasPrefix(upperSQL, "SELECT") || strings.HasPrefix(upperSQL, "WITH") || strings.HasPrefix(upperSQL, "TABLE")
	if isSelect {
		wrappedSQL := fmt.Sprintf("SELECT * FROM (%s) AS _eurobase_q LIMIT %d", rawSQL, maxRows)
		if err := pinStringParsing(ctx, tx); err != nil {
			return nil, nil, err
		}
		rows, err := tx.Query(ctx, wrappedSQL)
		if err != nil {
			return nil, nil, fmt.Errorf("execute query: %w", err)
		}
		defer rows.Close()
		fieldDescs := rows.FieldDescriptions()
		columns := make([]string, len(fieldDescs))
		for i, fd := range fieldDescs {
			columns[i] = fd.Name
		}
		results, err := scanRows(rows)
		if err != nil {
			return nil, nil, err
		}
		return columns, results, nil
	}
	tag, err := execCustomerStatement(ctx, tx, rawSQL)
	if err != nil {
		return nil, nil, fmt.Errorf("execute query: %w", err)
	}
	return []string{"result"}, []map[string]interface{}{
		{"result": fmt.Sprintf("%s (%d rows affected)", tag.String(), tag.RowsAffected())},
	}, nil
}

// StatementResult is the per-statement outcome of an ExecuteSQLTransaction call.
type StatementResult struct {
	Index           int                      `json:"index"`
	Command         string                   `json:"command"`
	RowCount        int64                    `json:"row_count"`
	Columns         []string                 `json:"columns,omitempty"`
	Rows            []map[string]interface{} `json:"rows,omitempty"`
	ExecutionTimeMs float64                  `json:"execution_time_ms"`
}

// StatementError is the failure of one statement in ExecuteSQLTransaction.
// Index is the statement's position in the input (as in StatementResult);
// the message is "statement <index>: <cause>".
type StatementError struct {
	Index int
	Err   error
	msg   string
}

func (e *StatementError) Error() string { return e.msg }
func (e *StatementError) Unwrap() error { return e.Err }

func statementError(i int, err error) error {
	return &StatementError{Index: i, Err: err, msg: fmt.Sprintf("statement %d: %v", i, err)}
}

// ExecuteSQLTransaction runs a slice of statements inside a single
// transaction. Each statement is sent on its own as a parameterless
// Exec/Query so the extended-protocol "first statement only" trap is
// avoided. If any statement fails the whole transaction is rolled back
// and the error is returned alongside the results gathered so far.
// runTxStatements runs each statement of a multi-statement transaction on an
// already-open tx (search_path / RLS / timeouts set by the caller) and
// returns the per-statement results, or a StatementError on the first
// failure. Shared by the pool path and the `_ddl` login path.
func (e *QueryEngine) runTxStatements(ctx context.Context, tx pgx.Tx, statements []string, maxRows int) ([]StatementResult, error) {
	results := make([]StatementResult, 0, len(statements))
	for i, raw := range statements {
		stmt := strings.TrimSpace(raw)
		stmt = strings.TrimRight(stmt, "; \t\r\n")
		stmt = strings.TrimSpace(stmt)
		if stmt == "" {
			continue
		}
		// Reject embedded multi-statement strings inside a single array
		// element — that's the same pgx pitfall, just one level down.
		if HasMultipleStatements(stmt) {
			msg := fmt.Sprintf("statement %d contains multiple statements; pass each as its own array element", i)
			return results, &StatementError{Index: i, Err: refusedf("%s", msg), msg: msg}
		}

		start := time.Now()
		upper := strings.ToUpper(stmt)
		isSelect := strings.HasPrefix(upper, "SELECT") || strings.HasPrefix(upper, "WITH") || strings.HasPrefix(upper, "TABLE") || strings.HasPrefix(upper, "VALUES") || strings.HasPrefix(upper, "SHOW") || strings.HasPrefix(upper, "EXPLAIN")

		if isSelect {
			wrapped := fmt.Sprintf("SELECT * FROM (%s) AS _eurobase_q LIMIT %d", stmt, maxRows)
			if err := pinStringParsing(ctx, tx); err != nil {
				return results, statementError(i, err)
			}
			rows, err := tx.Query(ctx, wrapped)
			if err != nil {
				return results, statementError(i, err)
			}
			fieldDescs := rows.FieldDescriptions()
			columns := make([]string, len(fieldDescs))
			for j, fd := range fieldDescs {
				columns[j] = fd.Name
			}
			scanned, err := scanRows(rows)
			rows.Close()
			if err != nil {
				return results, statementError(i, err)
			}
			results = append(results, StatementResult{
				Index:           i,
				Command:         "SELECT",
				RowCount:        int64(len(scanned)),
				Columns:         columns,
				Rows:            scanned,
				ExecutionTimeMs: float64(time.Since(start).Microseconds()) / 1000.0,
			})
			continue
		}

		tag, err := execCustomerStatement(ctx, tx, stmt)
		if err != nil {
			return results, statementError(i, err)
		}
		results = append(results, StatementResult{
			Index:           i,
			Command:         tag.String(),
			RowCount:        tag.RowsAffected(),
			ExecutionTimeMs: float64(time.Since(start).Microseconds()) / 1000.0,
		})
	}

	return results, nil
}

func (e *QueryEngine) ExecuteSQLTransaction(ctx context.Context, schemaName string, statements []string, maxRows int, readOnly ...bool) ([]StatementResult, error) {
	if maxRows <= 0 || maxRows > 1000 {
		maxRows = 1000
	}
	isReadOnly := len(readOnly) > 0 && readOnly[0]

	// Console/MCP multi-statement SQL on the shared cluster → the tenant's
	// `_ddl` login (step 6d). The runner opens the tx (read-only honoured via
	// tx options); setup sets search_path + service RLS + per-statement
	// timeout, then the statements run and the runner commits.
	if e.useDDLLogin(ctx) {
		var results []StatementResult
		setup := func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL search_path TO %s, public", quoteIdent(schemaName))); err != nil {
				return fmt.Errorf("set search_path: %w", err)
			}
			if err := e.applyRLSContext(ctx, tx); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = '10s'"); err != nil {
				return fmt.Errorf("set statement_timeout: %w", err)
			}
			return nil
		}
		err := e.ddlLogin.Run(ctx, schemaName, isReadOnly, setup, func(ctx context.Context, tx pgx.Tx) error {
			return withOwnerRightsGuard(ctx, tx, schemaName, func() error {
				var ferr error
				results, ferr = e.runTxStatements(ctx, tx, statements, maxRows)
				return ferr
			})
		})
		if err != nil {
			return results, err
		}
		return results, nil
	}

	pool, routed := e.pickPool(ctx)
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquire connection: %w", err)
	}
	// Customer SQL: reset session state before the connection goes back
	// to the shared pool (runs after the deferred tx rollback below).
	defer releaseClean(conn, pool)

	tx, err := conn.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	if err := applyDeveloperRole(ctx, tx, routed); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL search_path TO %s, public", quoteIdent(schemaName))); err != nil {
		return nil, fmt.Errorf("set search_path: %w", err)
	}
	if err := e.applyRLSContext(ctx, tx); err != nil {
		return nil, err
	}
	if isReadOnly {
		if _, err := tx.Exec(ctx, "SET TRANSACTION READ ONLY"); err != nil {
			return nil, fmt.Errorf("set transaction read only: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = '10s'"); err != nil {
		return nil, fmt.Errorf("set statement_timeout: %w", err)
	}

	var results []StatementResult
	err = withOwnerRightsGuard(ctx, tx, schemaName, func() error {
		var ferr error
		results, ferr = e.runTxStatements(ctx, tx, statements, maxRows)
		return ferr
	})
	if err != nil {
		return results, err
	}
	if err := tx.Commit(ctx); err != nil {
		return results, fmt.Errorf("commit: %w", err)
	}
	return results, nil
}

// scanRows converts pgx rows into a slice of maps, normalizing types
// (e.g., UUIDs from [16]byte to string) for clean JSON serialization.
func scanRows(rows pgx.Rows) ([]map[string]interface{}, error) {
	fieldDescs := rows.FieldDescriptions()
	var results []map[string]interface{}

	for rows.Next() {
		values, err := rows.Values()
		if err != nil {
			return nil, fmt.Errorf("read row values: %w", err)
		}

		row := make(map[string]interface{}, len(fieldDescs))
		for i, fd := range fieldDescs {
			row[fd.Name] = normalizeValue(values[i])
		}
		results = append(results, row)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate rows: %w", err)
	}

	return results, nil
}

// normalizeValue converts pgx-specific types to JSON-friendly representations.
func normalizeValue(v interface{}) interface{} {
	switch val := v.(type) {
	case [16]byte:
		// UUID: format as standard string "xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx"
		return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
			val[0:4], val[4:6], val[6:8], val[8:10], val[10:16])
	default:
		return v
	}
}

// releaseClean returns a connection that ran customer SQL (or customer
// code: RPC bodies, triggers) to its pool with no session state left
// behind (#641). Production pools reset every connection on release via
// their AfterRelease hook (db.WithSessionReset / PoolCache), off the
// request path; for a pool without a hook (tests, tools) the reset runs
// here, synchronously. If it fails the connection is closed, so the pool
// discards it.
//
// Note: this is not a substitute for a transaction-mode pooler's own
// reset — after COMMIT the next statement may reach a different server
// connection (see AGENTS.md § Connection pooling prerequisites).
func releaseClean(conn *pgxpool.Conn, pool *pgxpool.Pool) {
	// Config() copies the config — cheap next to the round trips here.
	if pool.Config().AfterRelease != nil {
		conn.Release()
		return
	}
	if !db.ResetSession(conn.Conn()) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn.Conn().Close(ctx) //nolint:errcheck
	}
	conn.Release()
}

// execCustomerStatement runs one customer statement over the extended
// query protocol, where the server itself refuses more than one
// statement — the backstop behind HasMultipleStatements. (pgx's Exec
// without arguments would use the simple protocol, which runs them all.)
func execCustomerStatement(ctx context.Context, tx pgx.Tx, sql string) (pgconn.CommandTag, error) {
	if err := pinStringParsing(ctx, tx); err != nil {
		return pgconn.CommandTag{}, err
	}
	res := tx.Conn().PgConn().ExecParams(ctx, sql, nil, nil, nil, nil).Read()
	return res.CommandTag, res.Err
}

// pinStringParsing makes the server tokenize string literals the way the
// lexical guards do, even if earlier customer code in the same
// transaction (a DO body, a function) changed it. Transaction-local.
func pinStringParsing(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, "SET LOCAL standard_conforming_strings = on")
	return err
}

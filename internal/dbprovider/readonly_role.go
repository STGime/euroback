package dbprovider

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// The read-only login of a dedicated database (eurobase_readonly, handed
// out on the console's Connection page) is a plain role: it owns nothing
// and can't bypass RLS. It used to get no rows and no error from every
// table with RLS (the system tables, and any app table with policies),
// because the policies admit only the service role or a signed-in app
// user. Two changes make it read every row:
//
//   - public.is_service_role() also answers true for the session role
//     eurobase_readonly (isServiceRoleSQL). That role has SELECT and
//     nothing else (provision_tenant, LockdownReadonlyGrants) and is a
//     member of no role, so this opens reads only. Token and vault tables
//     stay empty: their policies want the internal auth path. A role
//     setting (app.end_user_role) would have been simpler, but the
//     instance's owner isn't a superuser and can't put a custom setting
//     on a role.
//   - search_path = the project's schema first (query.TenantSearchPath),
//     so `SELECT … FROM notes` finds the project's tables unqualified.
//     A role setting for this database (roles are server-wide); applies
//     to new sessions.

const readonlyRoleName = "eurobase_readonly"

// isServiceRoleBody is public.is_service_role()'s body on a dedicated
// database. dedicated_bootstrap.sql creates it with exactly this body
// (pinned by a test).
const isServiceRoleBody = `
    SELECT current_setting('app.end_user_role', true) = 'service'
        OR current_user = 'eurobase_readonly'
`

// isServiceRoleBodyBefore is the body instances got before the read-only
// branch. EnsureReadonlyAccess replaces only that one, so a function the
// customer changed on their own database is left alone.
const isServiceRoleBodyBefore = `
    SELECT current_setting('app.end_user_role', true) = 'service'
`

const isServiceRoleSQL = `CREATE OR REPLACE FUNCTION public.is_service_role() RETURNS boolean
    LANGUAGE sql STABLE AS $$` + isServiceRoleBody + `$$`

// readonlySearchPath is query.TenantSearchPath(schema, true), spelled out
// here because internal/query's tests import this package (pinned by a
// test).
func readonlySearchPath(schema string) string {
	return pgx.Identifier{schema}.Sanitize() + ", ext_pgcrypto, public"
}

type readonlyRoleDB interface {
	QueryRow(context.Context, string, ...any) pgx.Row
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

// readonlyAccessState reports whether is_service_role() still has the body
// from before the read-only branch, and whether eurobase_readonly has a
// search_path setting in this database (any value).
func readonlyAccessState(ctx context.Context, db readonlyRoleDB) (oldBody, hasPath bool, err error) {
	var src *string
	err = db.QueryRow(ctx, `
		SELECT (SELECT p.prosrc FROM pg_catalog.pg_proc p
		         WHERE p.oid = pg_catalog.to_regprocedure('public.is_service_role()')),
		       coalesce((SELECT bool_or(c LIKE 'search_path=%')
		                   FROM pg_catalog.pg_db_role_setting s
		                   JOIN pg_catalog.pg_roles r ON r.oid = s.setrole
		                   CROSS JOIN LATERAL unnest(s.setconfig) AS c
		                  WHERE r.rolname = $1
		                    AND s.setdatabase = (SELECT oid FROM pg_catalog.pg_database
		                                          WHERE datname = pg_catalog.current_database())), false)`,
		readonlyRoleName).Scan(&src, &hasPath)
	if err != nil {
		return false, false, fmt.Errorf("read-only access: %w", err)
	}
	oldBody = src != nil && strings.TrimSpace(*src) == strings.TrimSpace(isServiceRoleBodyBefore)
	return oldBody, hasPath, nil
}

// ReadonlyAccessReady reports whether there's nothing for
// EnsureReadonlyAccess to do: is_service_role() isn't the old body (it has
// the read-only branch, or the customer changed it) and eurobase_readonly
// has a search_path setting (whatever its value).
func ReadonlyAccessReady(ctx context.Context, db readonlyRoleDB) (bool, error) {
	oldBody, hasPath, err := readonlyAccessState(ctx, db)
	return !oldBody && hasPath, err
}

// EnsureReadonlyAccess applies whichever of the two changes above is
// missing, as the instance's owner. Idempotent; never overwrites a
// function body or search_path the customer changed.
func EnsureReadonlyAccess(ctx context.Context, db readonlyRoleDB, schema string) error {
	oldBody, hasPath, err := readonlyAccessState(ctx, db)
	if err != nil {
		return err
	}
	if oldBody {
		if _, err := db.Exec(ctx, isServiceRoleSQL); err != nil {
			return fmt.Errorf("read-only access: replace is_service_role(): %w", err)
		}
	}
	if !hasPath {
		var dbName string
		if err := db.QueryRow(ctx, `SELECT pg_catalog.current_database()`).Scan(&dbName); err != nil {
			return fmt.Errorf("read-only access: %w", err)
		}
		if _, err := db.Exec(ctx, `ALTER ROLE eurobase_readonly IN DATABASE `+pgx.Identifier{dbName}.Sanitize()+
			` SET search_path TO `+readonlySearchPath(schema)); err != nil {
			return fmt.Errorf("read-only access: set search_path: %w", err)
		}
	}
	return nil
}

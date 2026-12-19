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
//     eurobase_readonly (isServiceRoleSQL). A direct session could already
//     set app.end_user_role itself; this saves the step. A role setting
//     would have been simpler, but the instance's owner isn't a superuser
//     and can't put a custom setting on a role.
//   - search_path = the project's schema first (query.TenantSearchPath),
//     so `SELECT … FROM notes` finds the project's tables unqualified.
//     A role setting for this database (roles are server-wide); applies
//     to new sessions.
//
// Because the service branch also opens RLS for writes, the role must
// hold no write privilege: EnsureReadonlyAccess revokes any it finds on
// the project's tables (the provider's privilege API grants more than its
// "readonly" name says; see LockdownReadonlyGrants), also in the owner's
// default privileges, on every pass.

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

type readonlyState struct {
	roleExists bool
	oldBody    bool // is_service_role() still has the body from before
	hasPath    bool // a search_path setting, role-wide or for this database
	writes     bool // a write privilege on a project table, or a default one
}

func readonlyAccessState(ctx context.Context, db readonlyRoleDB, schema string) (readonlyState, error) {
	var st readonlyState
	var src *string
	err := db.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = $1),
		       (SELECT p.prosrc FROM pg_catalog.pg_proc p
		         WHERE p.oid = pg_catalog.to_regprocedure('public.is_service_role()')),
		       coalesce((SELECT bool_or(c LIKE 'search_path=%')
		                   FROM pg_catalog.pg_db_role_setting s
		                   JOIN pg_catalog.pg_roles r ON r.oid = s.setrole
		                   CROSS JOIN LATERAL unnest(s.setconfig) AS c
		                  WHERE r.rolname = $1
		                    AND s.setdatabase IN (0, (SELECT oid FROM pg_catalog.pg_database
		                                               WHERE datname = pg_catalog.current_database()))), false),
		       EXISTS (SELECT 1 FROM pg_catalog.pg_class c
		                 JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		                WHERE n.nspname = $2 AND c.relkind IN ('r', 'p', 'v', 'm', 'f')
		                  AND EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = $1)
		                  AND pg_catalog.has_table_privilege($1, c.oid, 'INSERT, UPDATE, DELETE, TRUNCATE'))
		       OR EXISTS (SELECT 1 FROM pg_catalog.pg_default_acl d
		                   CROSS JOIN LATERAL pg_catalog.aclexplode(d.defaclacl) a
		                   JOIN pg_catalog.pg_roles r ON r.oid = a.grantee
		                  WHERE r.rolname = $1 AND d.defaclobjtype = 'r'
		                    AND a.privilege_type IN ('INSERT', 'UPDATE', 'DELETE', 'TRUNCATE'))`,
		readonlyRoleName, schema).Scan(&st.roleExists, &src, &st.hasPath, &st.writes)
	if err != nil {
		return st, fmt.Errorf("read-only access: %w", err)
	}
	st.oldBody = src != nil && strings.TrimSpace(*src) == strings.TrimSpace(isServiceRoleBodyBefore)
	return st, nil
}

// ReadonlyAccessReady reports whether there's nothing for
// EnsureReadonlyAccess to do on schema's database.
func ReadonlyAccessReady(ctx context.Context, db readonlyRoleDB, schema string) (bool, error) {
	st, err := readonlyAccessState(ctx, db, schema)
	if err != nil {
		return false, err
	}
	return !st.roleExists || (!st.oldBody && st.hasPath && !st.writes), nil
}

// EnsureReadonlyAccess, as the instance's owner: revokes any write
// privilege eurobase_readonly holds on the project's tables (also the
// owner's default privileges), then gives is_service_role() the read-only
// branch if it still has the old body and sets the role's search_path for
// this database if it has none. Idempotent; never changes a function body
// or a search_path the customer set. Nothing to do without the role.
func EnsureReadonlyAccess(ctx context.Context, db readonlyRoleDB, schema string) error {
	st, err := readonlyAccessState(ctx, db, schema)
	if err != nil || !st.roleExists {
		return err
	}
	if st.writes {
		s := pgx.Identifier{schema}.Sanitize()
		for _, q := range []string{
			`REVOKE INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER ON ALL TABLES IN SCHEMA ` + s + ` FROM eurobase_readonly`,
			`ALTER DEFAULT PRIVILEGES FOR ROLE eurobase_owner IN SCHEMA ` + s + ` REVOKE INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER ON TABLES FROM eurobase_readonly`,
			`ALTER DEFAULT PRIVILEGES FOR ROLE eurobase_owner REVOKE INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER ON TABLES FROM eurobase_readonly`,
		} {
			if _, err := db.Exec(ctx, q); err != nil {
				return fmt.Errorf("read-only access: revoke writes: %w", err)
			}
		}
		if again, err := readonlyAccessState(ctx, db, schema); err != nil {
			return err
		} else if again.writes {
			// A grant by another grantor, or another role's default
			// privileges: don't give the role the service branch.
			return fmt.Errorf("read-only access: eurobase_readonly still holds a write privilege after the revoke; is_service_role() left unchanged")
		}
	}
	if st.oldBody {
		if _, err := db.Exec(ctx, isServiceRoleSQL); err != nil {
			return fmt.Errorf("read-only access: replace is_service_role(): %w", err)
		}
	}
	if !st.hasPath {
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

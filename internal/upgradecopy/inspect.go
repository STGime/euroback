package upgradecopy

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/eurobase/euroback/internal/query"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Report is what Inspect found in a tenant schema on the shared cluster.
type Report struct {
	Schema string `json:"schema"`
	// SizeBytes: tables, indexes and TOAST of the schema.
	SizeBytes int64 `json:"size_bytes"`
	// Tables: ordinary tables, system tables included.
	Tables int `json:"tables"`
	// Extensions installed in the tenant schema itself (created on the
	// new database, in the same schema, before the copy).
	Extensions []string  `json:"extensions"`
	Findings   []Finding `json:"findings"`
}

// Blocking reports whether anything stops the copy.
func (r *Report) Blocking() bool { return Blocking(r.Findings) }

// InspectOptions tunes Inspect.
type InspectOptions struct {
	// LimitBytes is the target plan's database size. 0 = no check.
	LimitBytes int64
}

// dedicatedPublicFunctions are the functions in public that the dedicated
// bootstrap creates too (internal/dbprovider/dedicated_bootstrap.sql). A
// tenant object may depend on these; anything else in public it depends
// on (other than the members of extensions in allowedPublicExtensions)
// wouldn't exist on the new database.
var dedicatedPublicFunctions = []string{"current_end_user_id", "is_service_role", "is_internal_auth_path"}

// allowedPublicExtensions are the extensions every dedicated instance has
// in public: uuid-ossp (bootstrap) and pgcrypto (#1086, with the
// ext_pgcrypto wrappers).
var allowedPublicExtensions = []string{"uuid-ossp", "pgcrypto"}

// standardSystemPolicies are the policies provisioning puts on the system
// tables (shared and dedicated alike). Others aren't copied: the system
// tables on the new database get the standard set.
var standardSystemPolicies = map[string]bool{
	"user_self_access": true, "user_identities_policy": true,
	"refresh_tokens_policy": true, "email_tokens_policy": true,
	"storage_read": true, "storage_insert": true, "storage_update": true, "storage_delete": true,
	"shared_prefixes_read": true, "shared_prefixes_write": true,
	"vault_secrets_policy": true,
	"passkey_select":       true, "passkey_insert": true, "passkey_update": true, "passkey_delete": true,
	"webauthn_challenges_policy": true,
}

// systemColumns are the columns provisioning gives each system table, on
// the shared cluster and on a database of its own alike
// (TestSystemTableParity_DB checks both against this list). A column a
// project added to a system table (possible while console SQL ran as the
// migrator) has nowhere to go on the new database.
var systemColumns = map[string][]string{
	"email_tokens":             {"attempts", "created_at", "expires_at", "id", "token_hash", "token_type", "used_at", "user_id"},
	"refresh_tokens":           {"created_at", "expires_at", "id", "revoked_at", "token_hash", "user_id"},
	"storage_objects":          {"content_type", "created_at", "id", "key", "metadata", "size_bytes", "uploaded_by"},
	"storage_shared_prefixes":  {"created_at", "prefix", "visibility"},
	"user_identities":          {"created_at", "id", "identity_data", "last_sign_in_at", "provider", "provider_user_id", "updated_at", "user_id"},
	"user_passkey_credentials": {"aaguid", "attestation_type", "created_at", "credential_id", "flags", "id", "last_used_at", "nickname", "public_key", "sign_count", "transports", "user_id"},
	"users":                    {"avatar_url", "banned_at", "created_at", "display_name", "email", "email_confirmed_at", "id", "last_sign_in_at", "locale", "metadata", "password_hash", "phone", "phone_confirmed_at", "provider", "provider_user_id", "updated_at"},
	"vault_secrets":            {"created_at", "description", "id", "key_version", "name", "nonce", "secret", "updated_at"},
	"webauthn_challenges":      {"created_at", "expires_at", "id", "purpose", "session_data", "user_id"},
}

// sharedOnlyRoles are logins the shared cluster has and a dedicated
// instance doesn't (with the project's _ddl role, added per schema).
var sharedOnlyRoles = []string{"eurobase_migrator", "eurobase_developer", "eurobase_function_runner", "eurobase_api"}

// Inspect reads the tenant schema (read only, one snapshot) and reports
// what blocks a copy to a database of its own and what the owner should
// know. pool must see the catalogs and the schema's tables (the developer
// pool).
func Inspect(ctx context.Context, pool *pgxpool.Pool, schema string, opts InspectOptions) (*Report, error) {
	if !schemaNameRE.MatchString(schema) {
		return nil, fmt.Errorf("inspect: unexpected schema name %q", schema)
	}
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("inspect: begin: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	for _, s := range []string{
		"SET LOCAL search_path = pg_catalog, pg_temp",
		"SET LOCAL row_security = off",
		"SET LOCAL statement_timeout = '60s'",
	} {
		if _, err := tx.Exec(ctx, s); err != nil {
			return nil, fmt.Errorf("inspect: %w", err)
		}
	}
	return inspect(ctx, tx, schema, opts)
}

func inspect(ctx context.Context, tx pgx.Tx, schema string, opts InspectOptions) (*Report, error) {
	r := &Report{Schema: schema}
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = $1)`, schema).Scan(&exists); err != nil {
		return nil, fmt.Errorf("inspect: %w", err)
	}
	if !exists {
		return nil, fmt.Errorf("inspect: schema %s doesn't exist", schema)
	}
	system := query.TenantSystemTables()
	add := func(f Finding) { r.Findings = append(r.Findings, f) }

	// Size and table count.
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(sum(pg_total_relation_size(c.oid)), 0)::bigint,
		        count(*) FILTER (WHERE c.relkind = 'r')
		   FROM pg_class c
		  WHERE c.relnamespace = $1::regnamespace AND c.relkind IN ('r', 'm')`, schema).
		Scan(&r.SizeBytes, &r.Tables); err != nil {
		return nil, fmt.Errorf("inspect: size: %w", err)
	}
	if opts.LimitBytes > 0 {
		switch {
		case r.SizeBytes > opts.LimitBytes:
			add(block("size", "the data takes %s; the plan's database holds %s", humanBytes(r.SizeBytes), humanBytes(opts.LimitBytes)))
		case r.SizeBytes > opts.LimitBytes*8/10:
			add(warn("size", "the data takes %s of the plan's %s", humanBytes(r.SizeBytes), humanBytes(opts.LimitBytes)))
		}
	}

	// Extensions installed in the schema itself.
	exts, err := strings1(ctx, tx,
		`SELECT extname FROM pg_extension WHERE extnamespace = $1::regnamespace ORDER BY 1`, schema)
	if err != nil {
		return nil, fmt.Errorf("inspect: extensions: %w", err)
	}
	r.Extensions = exts
	for _, e := range exts {
		add(warn("extension", "extension %s is installed on the new database first, in the project's schema", e))
	}

	// Relations the copy can't carry.
	foreign, err := strings1(ctx, tx,
		`SELECT relname FROM pg_class WHERE relnamespace = $1::regnamespace AND relkind = 'f' ORDER BY 1`, schema)
	if err != nil {
		return nil, fmt.Errorf("inspect: foreign tables: %w", err)
	}
	for _, f := range foreign {
		add(block("foreign_table", "foreign table %s can't be copied", f))
	}

	// What the schema's objects depend on outside it.
	deps, err := externalDependencies(ctx, tx, schema)
	if err != nil {
		return nil, err
	}
	for _, d := range deps {
		add(block("dependency", "%s depends on %s, which a database of its own doesn't have", d.object, d.target))
	}

	// Roles the new database doesn't have.
	roleFindings, err := sharedRoleReferences(ctx, tx, schema)
	if err != nil {
		return nil, err
	}
	r.Findings = append(r.Findings, roleFindings...)

	// Vault rows still sealed with the legacy key (key_version 0): the
	// gateway and the runner refuse to open those from a customer-owned
	// database, so they are re-sealed on the shared cluster first.
	var legacy int
	if err := tx.QueryRow(ctx, fmt.Sprintf(
		`SELECT count(*) FROM %s WHERE key_version < 1`, qualified(schema, "vault_secrets"))).Scan(&legacy); err != nil {
		return nil, fmt.Errorf("inspect: vault: %w", err)
	}
	if legacy > 0 {
		add(block("vault_legacy_key", "%d vault secret(s) are sealed with the legacy key; re-seal them (RekeySchema) before the move", legacy))
	}

	// Changes to the platform's system tables: only their rows move.
	sysFindings, err := systemTableChanges(ctx, tx, schema, system)
	if err != nil {
		return nil, err
	}
	r.Findings = append(r.Findings, sysFindings...)

	// Large objects: only their oids would move (pg_dump --schema leaves
	// pg_largeobject out).
	lobs, err := strings1(ctx, tx, `
SELECT c.relname || '.' || a.attname FROM pg_class c JOIN pg_attribute a ON a.attrelid = c.oid
 WHERE c.relnamespace = $1::regnamespace AND c.relkind IN ('r', 'p') AND a.attnum > 0 AND NOT a.attisdropped
   AND (a.atttypid = 'oid'::regtype OR format_type(a.atttypid, NULL) IN ('lo', 'public.lo'))
 ORDER BY 1`, schema)
	if err != nil {
		return nil, fmt.Errorf("inspect: large objects: %w", err)
	}
	for _, l := range lobs {
		add(warn("large_object", "column %s holds oids; large objects aren't copied", l))
	}

	// Function bodies naming functions in public that a database of its
	// own doesn't have (pg_depend doesn't see into bodies).
	bodyRefs, err := publicBodyReferences(ctx, tx, schema)
	if err != nil {
		return nil, err
	}
	for _, b := range bodyRefs {
		add(warn("body_reference", "%s", b))
	}

	// Objects that run with their owner's rights. On the new database
	// their owner is the instance owner, which owns the tables.
	owner, err := ownerRightsObjects(ctx, tx, schema)
	if err != nil {
		return nil, err
	}
	for _, o := range owner {
		add(warn("owner_rights", "%s runs with its owner's rights; on the new database the owner is the database owner, which owns every table (row-level security doesn't apply to it)", o))
	}

	sort.SliceStable(r.Findings, func(i, j int) bool { return r.Findings[i].Blocking && !r.Findings[j].Blocking })
	return r, nil
}

type dependency struct{ object, target string }

// externalDependencies lists what objects in schema depend on (types,
// functions, operators, collations) outside schema and pg_catalog, minus
// what every dedicated instance provides.
func externalDependencies(ctx context.Context, tx pgx.Tx, schema string) ([]dependency, error) {
	rows, err := tx.Query(ctx, `
WITH ours AS (
    SELECT 'pg_class'::regclass AS classid, c.oid AS objid FROM pg_class c WHERE c.relnamespace = $1::regnamespace
    UNION ALL SELECT 'pg_proc'::regclass, p.oid FROM pg_proc p WHERE p.pronamespace = $1::regnamespace
    UNION ALL SELECT 'pg_type'::regclass, t.oid FROM pg_type t WHERE t.typnamespace = $1::regnamespace
    UNION ALL SELECT 'pg_constraint'::regclass, k.oid FROM pg_constraint k WHERE k.connamespace = $1::regnamespace
    UNION ALL SELECT 'pg_attrdef'::regclass, a.oid FROM pg_attrdef a JOIN pg_class c ON c.oid = a.adrelid WHERE c.relnamespace = $1::regnamespace
    UNION ALL SELECT 'pg_policy'::regclass, p.oid FROM pg_policy p JOIN pg_class c ON c.oid = p.polrelid WHERE c.relnamespace = $1::regnamespace
    UNION ALL SELECT 'pg_rewrite'::regclass, r.oid FROM pg_rewrite r JOIN pg_class c ON c.oid = r.ev_class WHERE c.relnamespace = $1::regnamespace
    UNION ALL SELECT 'pg_trigger'::regclass, t.oid FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid WHERE c.relnamespace = $1::regnamespace
),
-- Objects that belong to an extension installed in the schema are the
-- extension's (created again on the new database), not the project's.
ext_members AS (
    SELECT d.classid, d.objid FROM pg_depend d
      JOIN pg_extension e ON e.oid = d.refobjid AND d.refclassid = 'pg_extension'::regclass
     WHERE d.deptype = 'e'
),
targets AS (
    SELECT DISTINCT o.classid, o.objid, d.refclassid, d.refobjid
      FROM ours o
      JOIN pg_depend d ON d.classid = o.classid AND d.objid = o.objid
     WHERE d.deptype IN ('n', 'a')
       AND NOT EXISTS (SELECT 1 FROM ext_members m WHERE m.classid = o.classid AND m.objid = o.objid)
),
resolved AS (
    SELECT t.*,
           CASE t.refclassid
             WHEN 'pg_proc'::regclass THEN (SELECT pronamespace FROM pg_proc WHERE oid = t.refobjid)
             WHEN 'pg_type'::regclass THEN (SELECT typnamespace FROM pg_type WHERE oid = t.refobjid)
             WHEN 'pg_operator'::regclass THEN (SELECT oprnamespace FROM pg_operator WHERE oid = t.refobjid)
             WHEN 'pg_collation'::regclass THEN (SELECT collnamespace FROM pg_collation WHERE oid = t.refobjid)
             WHEN 'pg_opclass'::regclass THEN (SELECT opcnamespace FROM pg_opclass WHERE oid = t.refobjid)
             WHEN 'pg_class'::regclass THEN (SELECT relnamespace FROM pg_class WHERE oid = t.refobjid)
           END AS refns,
           (SELECT e.extname FROM pg_depend x JOIN pg_extension e ON e.oid = x.refobjid
             WHERE x.classid = t.refclassid AND x.objid = t.refobjid
               AND x.refclassid = 'pg_extension'::regclass AND x.deptype = 'e' LIMIT 1) AS refext
      FROM targets t
)
SELECT DISTINCT pg_describe_object(classid, objid, 0), pg_describe_object(refclassid, refobjid, 0),
       n.nspname, COALESCE(refext, ''),
       CASE WHEN refclassid = 'pg_proc'::regclass THEN (SELECT proname FROM pg_proc WHERE oid = refobjid) ELSE '' END
  FROM resolved r
  JOIN pg_namespace n ON n.oid = r.refns
 WHERE n.nspname NOT IN ($2, 'pg_catalog', 'information_schema')
 ORDER BY 1, 2`, schema, schema)
	if err != nil {
		return nil, fmt.Errorf("inspect: dependencies: %w", err)
	}
	defer rows.Close()
	var out []dependency
	for rows.Next() {
		var obj, target, ns, ext, proname string
		if err := rows.Scan(&obj, &target, &ns, &ext, &proname); err != nil {
			return nil, fmt.Errorf("inspect: dependencies: %w", err)
		}
		if allowedDependency(ns, ext, proname) {
			continue
		}
		if ext != "" {
			target = fmt.Sprintf("%s (extension %s in %s)", target, ext, ns)
		}
		out = append(out, dependency{object: obj, target: target})
	}
	return out, rows.Err()
}

func allowedDependency(ns, ext, proname string) bool {
	switch ns {
	case "ext_pgcrypto":
		return true
	case "public":
		for _, e := range allowedPublicExtensions {
			if ext == e {
				return true
			}
		}
		if ext == "" {
			for _, f := range dedicatedPublicFunctions {
				if proname == f {
					return true
				}
			}
		}
	}
	return false
}

// sharedRoleReferences finds the schema's objects that name a role the
// new database doesn't have: policies for such a role (the restore fails
// on them), and function settings or bodies that switch to one.
func sharedRoleReferences(ctx context.Context, tx pgx.Tx, schema string) ([]Finding, error) {
	var out []Finding
	funcRole := schema + "_func"
	rows, err := tx.Query(ctx, `
SELECT c.relname, p.polname, r.rolname
  FROM pg_policy p
  JOIN pg_class c ON c.oid = p.polrelid
  CROSS JOIN LATERAL unnest(p.polroles) AS pr(oid)
  JOIN pg_roles r ON r.oid = pr.oid
 WHERE c.relnamespace = $1::regnamespace
   AND pr.oid <> 0
   AND r.rolname NOT IN ('eurobase_gateway', $2)
 ORDER BY 1, 2, 3`, schema, funcRole)
	if err != nil {
		return nil, fmt.Errorf("inspect: policy roles: %w", err)
	}
	for rows.Next() {
		var table, policy, role string
		if err := rows.Scan(&table, &policy, &role); err != nil {
			rows.Close()
			return nil, fmt.Errorf("inspect: policy roles: %w", err)
		}
		out = append(out, block("policy_role", "policy %s on %s applies to role %s, which a database of its own doesn't have", policy, table, role))
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("inspect: policy roles: %w", err)
	}

	needles := append([]string{schema + "_ddl"}, sharedOnlyRoles...)
	rows, err = tx.Query(ctx, `
SELECT p.oid::regprocedure::text,
       COALESCE(array_to_string(p.proconfig, ' '), ''),
       COALESCE(p.prosrc, '')
  FROM pg_proc p
 WHERE p.pronamespace = $1::regnamespace
   AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_proc'::regclass AND d.objid = p.oid AND d.deptype = 'e')
 ORDER BY 1`, schema)
	if err != nil {
		return nil, fmt.Errorf("inspect: functions: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var name, config, src string
		if err := rows.Scan(&name, &config, &src); err != nil {
			return nil, fmt.Errorf("inspect: functions: %w", err)
		}
		lc := strings.ToLower(config)
		if strings.Contains(lc, "role=") || strings.Contains(lc, "session_authorization=") {
			out = append(out, block("function_role", "function %s switches role (SET %s)", name, config))
			continue
		}
		ls := strings.ToLower(src)
		for _, n := range needles {
			if strings.Contains(ls, n) {
				out = append(out, block("function_role", "function %s names role %s, which a database of its own doesn't have", name, n))
				break
			}
		}
	}
	return out, rows.Err()
}

// systemTableChanges reports what a project added to the platform's
// system tables beyond their rows: triggers (app logic that would stop
// running) block; other policies, indexes and constraints are dropped
// (the new database has the standard ones) and reported.
func systemTableChanges(ctx context.Context, tx pgx.Tx, schema string, system []string) ([]Finding, error) {
	var out []Finding
	cols, err := columnTypes(ctx, tx, schema)
	if err != nil {
		return nil, fmt.Errorf("inspect: system columns: %w", err)
	}
	known := map[string]bool{}
	for t, cs := range systemColumns {
		for _, c := range cs {
			known[t+"."+c] = true
		}
	}
	isSystem := map[string]bool{}
	for _, t := range system {
		isSystem[t] = true
	}
	var extra []string
	for k := range cols {
		if t, _, ok := strings.Cut(k, "."); ok && isSystem[t] && !known[k] {
			extra = append(extra, k)
		}
	}
	sort.Strings(extra)
	for _, k := range extra {
		out = append(out, block("system_column", "column %s was added to a system table; a database of its own doesn't have it", k))
	}
	rows, err := tx.Query(ctx, `
SELECT c.relname, t.tgname FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid
 WHERE c.relnamespace = $1::regnamespace AND c.relname = ANY($2) AND NOT t.tgisinternal
 ORDER BY 1, 2`, schema, system)
	if err != nil {
		return nil, fmt.Errorf("inspect: system triggers: %w", err)
	}
	for rows.Next() {
		var table, trig string
		if err := rows.Scan(&table, &trig); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, block("system_trigger", "trigger %s on the system table %s isn't copied; remove it or move its logic before the move", trig, table))
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = tx.Query(ctx, `
SELECT c.relname, p.polname FROM pg_policy p JOIN pg_class c ON c.oid = p.polrelid
 WHERE c.relnamespace = $1::regnamespace AND c.relname = ANY($2)
 ORDER BY 1, 2`, schema, system)
	if err != nil {
		return nil, fmt.Errorf("inspect: system policies: %w", err)
	}
	for rows.Next() {
		var table, pol string
		if err := rows.Scan(&table, &pol); err != nil {
			rows.Close()
			return nil, err
		}
		if !standardSystemPolicies[pol] {
			out = append(out, warn("system_policy", "policy %s on the system table %s isn't copied; the new database has the standard policies", pol, table))
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Indexes and constraints a project added (provisioning's own are
	// named idx_*, *_pkey, *_key, *_fkey, *_check by Postgres or us).
	rows, err = tx.Query(ctx, `
SELECT c.relname, i.relname, 'index'
  FROM pg_index x JOIN pg_class i ON i.oid = x.indexrelid JOIN pg_class c ON c.oid = x.indrelid
 WHERE c.relnamespace = $1::regnamespace AND c.relname = ANY($2)
   AND NOT EXISTS (SELECT 1 FROM pg_constraint k WHERE k.conindid = i.oid)
   AND i.relname NOT LIKE 'idx\_%'
UNION ALL
SELECT c.relname, k.conname, 'constraint'
  FROM pg_constraint k JOIN pg_class c ON c.oid = k.conrelid
 WHERE c.relnamespace = $1::regnamespace AND c.relname = ANY($2)
   AND k.contype IN ('f', 'c', 'u', 'x')
   AND k.conname !~ '_(fkey|check|key|excl)$'
 ORDER BY 1, 2`, schema, system)
	if err != nil {
		return nil, fmt.Errorf("inspect: system indexes: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var table, name, kind string
		if err := rows.Scan(&table, &name, &kind); err != nil {
			return nil, err
		}
		out = append(out, warn("system_"+kind, "%s %s on the system table %s isn't copied", kind, name, table))
	}
	return out, rows.Err()
}

// ownerRightsObjects lists SECURITY DEFINER functions, views without
// security_invoker, materialized views and rules in schema.
func ownerRightsObjects(ctx context.Context, tx pgx.Tx, schema string) ([]string, error) {
	return strings1(ctx, tx, `
SELECT 'function ' || p.oid::regprocedure::text FROM pg_proc p
 WHERE p.pronamespace = $1::regnamespace AND p.prosecdef
   AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_proc'::regclass AND d.objid = p.oid AND d.deptype = 'e')
UNION ALL
SELECT 'view ' || c.relname FROM pg_class c
 WHERE c.relnamespace = $1::regnamespace AND c.relkind = 'v'
   AND NOT COALESCE('security_invoker=true' = ANY(c.reloptions) OR 'security_invoker=on' = ANY(c.reloptions), false)
UNION ALL
SELECT 'materialized view ' || c.relname FROM pg_class c
 WHERE c.relnamespace = $1::regnamespace AND c.relkind = 'm'
UNION ALL
SELECT 'rule ' || r.rulename || ' on ' || c.relname FROM pg_rewrite r JOIN pg_class c ON c.oid = r.ev_class
 WHERE c.relnamespace = $1::regnamespace AND r.rulename <> '_RETURN'
ORDER BY 1`, schema)
}

func strings1(ctx context.Context, tx pgx.Tx, sql string, args ...any) ([]string, error) {
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// publicBodyReferences lists functions of the schema whose bodies name a
// function in public that a database of its own doesn't have.
func publicBodyReferences(ctx context.Context, tx pgx.Tx, schema string) ([]string, error) {
	rows, err := tx.Query(ctx, `
SELECT p.oid::regprocedure::text, COALESCE(p.prosrc, '') FROM pg_proc p
 WHERE p.pronamespace = $1::regnamespace
   AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_proc'::regclass AND d.objid = p.oid AND d.deptype = 'e')
 ORDER BY 1`, schema)
	if err != nil {
		return nil, fmt.Errorf("inspect: function bodies: %w", err)
	}
	type fn struct{ name, src string }
	var fns []fn
	for rows.Next() {
		var f fn
		if err := rows.Scan(&f.name, &f.src); err != nil {
			rows.Close()
			return nil, err
		}
		fns = append(fns, f)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Functions in public that a dedicated instance has too.
	allowed := map[string]bool{}
	for _, f := range dedicatedPublicFunctions {
		allowed[f] = true
	}
	extFns, err := strings1(ctx, tx, `
SELECT DISTINCT p.proname::text FROM pg_proc p
  JOIN pg_depend d ON d.classid = 'pg_proc'::regclass AND d.objid = p.oid AND d.deptype = 'e'
  JOIN pg_extension e ON e.oid = d.refobjid
 WHERE p.pronamespace = 'public'::regnamespace AND e.extname = ANY($1)`, allowedPublicExtensions)
	if err != nil {
		return nil, fmt.Errorf("inspect: extension functions: %w", err)
	}
	for _, f := range extFns {
		allowed[f] = true
	}
	var out []string
	for _, f := range fns {
		seen := map[string]bool{}
		for _, m := range publicRefRE.FindAllStringSubmatch(f.src, -1) {
			name := strings.ToLower(m[1])
			if allowed[name] || seen[name] {
				continue
			}
			seen[name] = true
			out = append(out, fmt.Sprintf("function %s calls public.%s, which a database of its own may not have", f.name, name))
		}
	}
	return out, nil
}

package upgradecopy

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
)

// targetOnlyFunctions are functions the target's schema has and the
// source's doesn't: the edge-functions vault helper EnsureFuncRole adds
// on a dedicated instance.
var targetOnlyFunctions = []string{"runner_vault_get"}

// inventorySQL lists the schema's objects as "<kind> <name>" lines, minus
// what the copy doesn't carry (the system tables' own indexes,
// constraints, policies and triggers: the target has provisioning's;
// the bootstrap's functions; extension members). $1 schema, $2 system
// tables, $3 functions to leave out. The catalog is read with
// search_path = pg_catalog, so names outside pg_catalog are qualified.
const inventorySQL = `
WITH ext AS (
    SELECT d.classid, d.objid FROM pg_depend d WHERE d.deptype = 'e'
),
rels AS (
    SELECT c.* FROM pg_class c
     WHERE c.relnamespace = $1::regnamespace
       AND NOT EXISTS (SELECT 1 FROM ext WHERE ext.classid = 'pg_class'::regclass AND ext.objid = c.oid)
),
user_tables AS (
    SELECT oid, relname FROM rels WHERE relkind IN ('r', 'p') AND NOT (relname = ANY($2))
)
SELECT line FROM (
    SELECT CASE relkind
             WHEN 'r' THEN 'table ' || relname || ' rls=' || relrowsecurity::text || ' force=' || relforcerowsecurity::text
             WHEN 'p' THEN 'partitioned table ' || relname || ' rls=' || relrowsecurity::text || ' force=' || relforcerowsecurity::text
             WHEN 'v' THEN 'view ' || relname || ' ' || COALESCE(array_to_string(reloptions, ','), '')
             WHEN 'm' THEN 'materialized view ' || relname
             WHEN 'S' THEN 'sequence ' || relname
             WHEN 'c' THEN 'composite type ' || relname
             WHEN 'f' THEN 'foreign table ' || relname
           END AS line
      FROM rels
     WHERE relkind IN ('r', 'p', 'v', 'm', 'S', 'c', 'f')
       AND NOT (relkind IN ('r', 'p') AND relname = ANY($2))
       -- Sequences of the system tables' columns.
       AND NOT (relkind = 'S' AND EXISTS (
             SELECT 1 FROM pg_depend d JOIN pg_class t ON t.oid = d.refobjid
              WHERE d.classid = 'pg_class'::regclass AND d.objid = rels.oid
                AND d.refclassid = 'pg_class'::regclass AND d.deptype IN ('a', 'i')
                AND t.relnamespace = $1::regnamespace AND t.relname = ANY($2)))
    UNION ALL
    SELECT 'index ' || t.relname || '.' || i.relname
      FROM pg_index x JOIN pg_class i ON i.oid = x.indexrelid JOIN user_tables t ON t.oid = x.indrelid
    UNION ALL
    SELECT 'constraint ' || t.relname || '.' || k.conname || ' ' || k.contype::text
      FROM pg_constraint k JOIN user_tables t ON t.oid = k.conrelid
    UNION ALL
    SELECT 'policy ' || t.relname || '.' || p.polname || ' ' || p.polcmd::text || ' ' || p.polpermissive::text
      FROM pg_policy p JOIN user_tables t ON t.oid = p.polrelid
    UNION ALL
    SELECT 'trigger ' || t.relname || '.' || g.tgname || ' ' || g.tgenabled::text
      FROM pg_trigger g JOIN user_tables t ON t.oid = g.tgrelid
     WHERE NOT g.tgisinternal
    UNION ALL
    SELECT 'rule ' || c.relname || '.' || r.rulename
      FROM pg_rewrite r JOIN rels c ON c.oid = r.ev_class
     WHERE r.rulename <> '_RETURN' AND NOT (c.relname = ANY($2))
    UNION ALL
    SELECT CASE p.prokind WHEN 'p' THEN 'procedure ' ELSE 'function ' END
           || p.proname || '(' || pg_get_function_identity_arguments(p.oid) || ')'
           || CASE WHEN p.prosecdef THEN ' definer' ELSE '' END
      FROM pg_proc p
     WHERE p.pronamespace = $1::regnamespace
       AND NOT (p.proname = ANY($3) AND p.pronargs = 0)
       AND NOT (p.proname = ANY($4))
       AND NOT EXISTS (SELECT 1 FROM ext WHERE ext.classid = 'pg_proc'::regclass AND ext.objid = p.oid)
    UNION ALL
    SELECT 'type ' || t.typname || ' ' || t.typtype::text
      FROM pg_type t
     WHERE t.typnamespace = $1::regnamespace AND t.typtype IN ('e', 'd', 'r', 'm')
       AND NOT EXISTS (SELECT 1 FROM ext WHERE ext.classid = 'pg_type'::regclass AND ext.objid = t.oid)
) objects
ORDER BY 1`

func inventory(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, schema string, system []string) ([]string, error) {
	boot := make([]string, len(bootstrapFunctions))
	for i, f := range bootstrapFunctions {
		boot[i] = strings.TrimSuffix(f, "()")
	}
	rows, err := q.Query(ctx, inventorySQL, schema, system, boot, targetOnlyFunctions)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// verify compares the target with what was read from the source
// snapshot: every table's rows (count and checksum), sequence values,
// column types, the schema's objects, the rights of the SDK role, the
// function role and PUBLIC, and the bootstrap functions' bodies.
//
// It runs in a transaction that is rolled back: tables with FORCE ROW
// LEVEL SECURITY are read in a savepoint that switches it off, since the
// instance owner isn't a superuser and its own policies would filter the
// count (row_security = off makes any other filtering an error instead).
func verify(ctx context.Context, dconn *pgx.Conn, schema string, plan *sourcePlan, res *Result) error {
	dtx, err := dconn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("upgradecopy: verify: begin: %w", err)
	}
	defer dtx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck
	if err := applySettings(ctx, dtx,
		"SET LOCAL search_path = pg_catalog, pg_temp",
		"SET LOCAL row_security = off",
		"SET LOCAL lock_timeout = '10s'",
	); err != nil {
		return fmt.Errorf("upgradecopy: verify: %w", err)
	}

	var problems []string
	cols := map[string][]string{}
	for _, t := range plan.tables {
		cols[t.name] = t.columns
	}
	for _, t := range res.Tables {
		var forced bool
		if err := dtx.QueryRow(ctx, `SELECT relforcerowsecurity FROM pg_class WHERE oid = $1::regclass`, qualified(schema, t.Table)).Scan(&forced); err != nil {
			return fmt.Errorf("upgradecopy: verify %s: %w", t.Table, err)
		}
		reader := dtx
		if forced {
			sp, err := dtx.Begin(ctx)
			if err != nil {
				return fmt.Errorf("upgradecopy: verify %s: %w", t.Table, err)
			}
			if _, err := sp.Exec(ctx, "ALTER TABLE "+qualified(schema, t.Table)+" NO FORCE ROW LEVEL SECURITY"); err != nil {
				_ = sp.Rollback(ctx)
				return fmt.Errorf("upgradecopy: verify %s: %w", t.Table, err)
			}
			reader = sp
		}
		h, err := readHash(ctx, reader, schema, t.Table, cols[t.Table])
		if forced {
			_ = reader.Rollback(ctx)
		}
		if err != nil {
			return fmt.Errorf("upgradecopy: verify %s: %w", t.Table, err)
		}
		if h.rows != t.Rows || h.sum != t.Checksum {
			problems = append(problems, fmt.Sprintf("table %s: %d rows on the source, %d on the target (checksums %s)",
				t.Table, t.Rows, h.rows, map[bool]string{true: "match", false: "differ"}[h.sum == t.Checksum]))
		}
	}
	for _, s := range plan.sequences {
		var last int64
		var called bool
		if err := dtx.QueryRow(ctx, fmt.Sprintf(`SELECT last_value, is_called FROM %s`, qualified(schema, s.name))).Scan(&last, &called); err != nil {
			return fmt.Errorf("upgradecopy: verify sequence %s: %w", s.name, err)
		}
		if last != s.lastValue || called != s.isCalled {
			problems = append(problems, fmt.Sprintf("sequence %s: %d/%t on the source, %d/%t on the target", s.name, s.lastValue, s.isCalled, last, called))
		}
	}

	compare := func(what string, src []string, read func() ([]string, error)) error {
		dst, err := read()
		if err != nil {
			return fmt.Errorf("upgradecopy: verify: target %s: %w", what, err)
		}
		onlySrc, onlyDst := diff(src, dst)
		for _, o := range onlySrc {
			problems = append(problems, what+" missing on the target: "+o)
		}
		for _, o := range onlyDst {
			problems = append(problems, what+" only on the target: "+o)
		}
		return nil
	}
	if err := compare("object", plan.inventory, func() ([]string, error) { return inventory(ctx, dtx, schema, plan.systemTables) }); err != nil {
		return err
	}
	if err := compare("right", plan.privileges, func() ([]string, error) {
		return privileges(ctx, dtx, schema, plan.systemTables, plan.columnACLTables)
	}); err != nil {
		return err
	}
	if err := compare("bootstrap function", plan.bootstrapBodies, func() ([]string, error) { return bootstrapBodies(ctx, dtx, schema) }); err != nil {
		return err
	}
	srcTypes := make([]string, 0, len(plan.columnTypes))
	for k, v := range plan.columnTypes {
		srcTypes = append(srcTypes, k+" "+v)
	}
	if err := compare("column", srcTypes, func() ([]string, error) {
		m, err := columnTypes(ctx, dtx, schema)
		out := make([]string, 0, len(m))
		for k, v := range m {
			out = append(out, k+" "+v)
		}
		return out, err
	}); err != nil {
		return err
	}

	if len(problems) > 0 {
		const max = 20
		sort.Strings(problems)
		if len(problems) > max {
			problems = append(problems[:max], fmt.Sprintf("… and %d more", len(problems)-max))
		}
		return fmt.Errorf("%w: %s", ErrVerify, strings.Join(problems, "; "))
	}
	return nil
}

func diff(a, b []string) (onlyA, onlyB []string) {
	count := map[string]int{}
	for _, x := range a {
		count[x]++
	}
	for _, x := range b {
		count[x]--
	}
	for k, n := range count {
		for ; n > 0; n-- {
			onlyA = append(onlyA, k)
		}
		for ; n < 0; n++ {
			onlyB = append(onlyB, k)
		}
	}
	sort.Strings(onlyA)
	sort.Strings(onlyB)
	return onlyA, onlyB
}

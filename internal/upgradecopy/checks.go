package upgradecopy

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
)

// copySettings pin how values are written as text, the same on both
// sides: COPY (text format) and the row hashes depend on them.
var copySettings = []string{
	"SET LOCAL DateStyle = 'ISO, YMD'",
	"SET LOCAL IntervalStyle = 'postgres'",
	"SET LOCAL TimeZone = 'UTC'",
	"SET LOCAL bytea_output = 'hex'",
	"SET LOCAL extra_float_digits = 1",
}

func applySettings(ctx context.Context, tx pgx.Tx, extra ...string) error {
	for _, s := range append(append([]string{}, copySettings...), extra...) {
		if _, err := tx.Exec(ctx, s); err != nil {
			return err
		}
	}
	return nil
}

// hashSQL returns, for a table's rows, the count and an order-independent
// checksum of the given columns (sum of the first 60 bits of each row's
// md5): constant memory, and any changed, missing or extra row changes it.
func hashSQL(schema, table string, columns []string) string {
	cols := make([]string, len(columns))
	for i, c := range columns {
		cols[i] = "r." + ident(c)
	}
	return fmt.Sprintf(
		`SELECT count(*), COALESCE(sum(('x' || substr(md5(ROW(%s)::text), 1, 15))::bit(60)::bigint), 0)::text
		   FROM ONLY %s AS r`, strings.Join(cols, ", "), qualified(schema, table))
}

type tableHash struct {
	rows int64
	sum  string
}

func readHash(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, schema, table string, columns []string) (tableHash, error) {
	var h tableHash
	err := q.QueryRow(ctx, hashSQL(schema, table, columns)).Scan(&h.rows, &h.sum)
	return h, err
}

// columnTypesSQL: every column's type of the schema's tables ($1).
const columnTypesSQL = `
SELECT c.relname || '.' || a.attname, format_type(a.atttypid, a.atttypmod)
  FROM pg_class c JOIN pg_attribute a ON a.attrelid = c.oid
 WHERE c.relnamespace = $1::regnamespace AND c.relkind IN ('r', 'p')
   AND a.attnum > 0 AND NOT a.attisdropped`

func columnTypes(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, schema string) (map[string]string, error) {
	rows, err := q.Query(ctx, columnTypesSQL, schema)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

// privilegeRoles are the roles whose rights on the project's own tables
// and views must stay as they were: the SDK's role, the project's
// function role, and PUBLIC. --no-privileges drops the dump's grants, and
// the target's default privileges grant the SDK role every DML right, so
// a customer's REVOKE (e.g. a table end users may only read) would be
// lost without this.
func privilegeRoles(schema string) []string {
	return []string{"eurobase_gateway", schema + "_func", "public"}
}

// privilegesSQL lists table-level rights ($1 schema, $2 roles, $3 system
// tables left out) and column-level rights of the tables in $4, as
// tab-separated "<relation> <column or empty> <role> <privilege> <bool>"
// lines (names may hold spaces or dots).
const privilegesSQL = `
WITH rels AS (
    SELECT c.oid, c.relname FROM pg_class c
     WHERE c.relnamespace = $1::regnamespace AND c.relkind IN ('r', 'p', 'v', 'm')
       AND NOT (c.relname = ANY($3))
       AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype = 'e')
)
SELECT line FROM (
    SELECT concat_ws(E'\t', rels.relname, '', r.role, p.priv, has_table_privilege(r.role, rels.oid, p.priv)::text) AS line
      FROM rels, unnest($2::text[]) AS r(role), (VALUES ('SELECT'), ('INSERT'), ('UPDATE'), ('DELETE')) AS p(priv)
    UNION ALL
    SELECT concat_ws(E'\t', rels.relname, a.attname, r.role, p.priv,
                     has_column_privilege(r.role, rels.oid, a.attnum, p.priv)::text)
      FROM rels JOIN pg_attribute a ON a.attrelid = rels.oid AND a.attnum > 0 AND NOT a.attisdropped,
           unnest($2::text[]) AS r(role), (VALUES ('SELECT'), ('INSERT'), ('UPDATE')) AS p(priv)
     WHERE rels.relname = ANY($4)
) s ORDER BY 1`

// columnACLTablesSQL: the tables of $1 with column-level grants.
const columnACLTablesSQL = `
SELECT DISTINCT c.relname FROM pg_class c JOIN pg_attribute a ON a.attrelid = c.oid
 WHERE c.relnamespace = $1::regnamespace AND a.attacl IS NOT NULL AND a.attnum > 0`

func privileges(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, schema string, system, columnTables []string) ([]string, error) {
	rows, err := q.Query(ctx, privilegesSQL, schema, privilegeRoles(schema), system, columnTables)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

type privLine struct {
	rel, col, role, priv string
	has                  bool
}

func parsePriv(line string) (privLine, bool) {
	f := strings.Split(line, "\t")
	if len(f) != 5 {
		return privLine{}, false
	}
	return privLine{rel: f[0], col: f[1], role: f[2], priv: f[3], has: f[4] == "true"}, true
}

func (p privLine) key() string { return p.rel + "\t" + p.col + "\t" + p.role + "\t" + p.priv }

// applyPrivileges makes the target's rights of privilegeRoles on the
// project's relations what they were on the source: table-level first,
// then column-level grants. Verify compares the result.
func applyPrivileges(ctx context.Context, conn *pgx.Conn, schema string, plan *sourcePlan) error {
	want := map[string]bool{}
	for _, l := range plan.privileges {
		if p, ok := parsePriv(l); ok {
			want[p.key()] = p.has
		}
	}
	grantee := func(role string) string {
		if role == "public" {
			return "PUBLIC"
		}
		return ident(role)
	}
	for pass := 0; pass < 2; pass++ {
		have, err := privileges(ctx, conn, schema, plan.systemTables, plan.columnACLTables)
		if err != nil {
			return fmt.Errorf("upgradecopy: target privileges: %w", err)
		}
		for _, l := range have {
			p, ok := parsePriv(l)
			if !ok {
				continue
			}
			w, known := want[p.key()]
			if !known || w == p.has {
				continue
			}
			var stmt string
			switch {
			case p.col == "" && pass == 0 && w:
				stmt = fmt.Sprintf("GRANT %s ON %s TO %s", p.priv, qualified(schema, p.rel), grantee(p.role))
			case p.col == "" && pass == 0:
				stmt = fmt.Sprintf("REVOKE %s ON %s FROM %s", p.priv, qualified(schema, p.rel), grantee(p.role))
			case p.col != "" && pass == 1 && w:
				// A column can't be revoked below its table's grant; the
				// table-level pass already matched the source.
				stmt = fmt.Sprintf("GRANT %s (%s) ON %s TO %s", p.priv, ident(p.col), qualified(schema, p.rel), grantee(p.role))
			default:
				continue
			}
			if _, err := conn.Exec(ctx, stmt); err != nil {
				return fmt.Errorf("upgradecopy: %s: %w", stmt, err)
			}
		}
	}
	return nil
}

// bootstrapBodiesSQL: the bodies of the bootstrap functions in $1 ($2
// names), whitespace folded.
const bootstrapBodiesSQL = `
SELECT proname || ': ' || regexp_replace(prosrc, '\s+', ' ', 'g') || ' ' || provolatile::text || ' ' || prosecdef::text
  FROM pg_proc WHERE pronamespace = $1::regnamespace AND proname = ANY($2) AND pronargs = 0 ORDER BY 1`

func bootstrapBodies(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, schema string) ([]string, error) {
	names := make([]string, len(bootstrapFunctions))
	for i, f := range bootstrapFunctions {
		names[i] = strings.TrimSuffix(f, "()")
	}
	rows, err := q.Query(ctx, bootstrapBodiesSQL, schema, names)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// publicRefRE finds public.<name> in function bodies (pg_depend doesn't
// track references inside a body).
var publicRefRE = regexp.MustCompile(`(?i)\bpublic\s*\.\s*"?([a-z_][a-z0-9_]*)`)

package query

// PgcryptoSchema holds the pgcrypto functions every project on the shared
// cluster may call (migration 000170): thin wrappers around the extension,
// which itself stays in public. It comes right after the project's own
// schema on every path, so an unqualified digest() / gen_random_bytes() /
// crypt() resolves to these wrappers, also where public is on the path. A
// database without the schema (a Team instance) ignores the entry.
const PgcryptoSchema = "ext_pgcrypto"

// TenantSearchPath is the search_path value for SQL running in a tenant
// schema: the schema itself, the shared extension schema, then public when
// includePublic. Every path that sets a tenant's search_path uses it (the
// functions runner and cron mirror it), so project SQL resolves the same
// names everywhere.
func TenantSearchPath(schemaName string, includePublic bool) string {
	p := quoteIdent(schemaName) + ", " + PgcryptoSchema
	if includePublic {
		p += ", public"
	}
	return p
}

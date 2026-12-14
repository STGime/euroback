package upgradecopy

import (
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

// schemaNameRE is the only shape of tenant schema this package touches.
// It also keeps the name safe inside pg_dump's --schema pattern.
var schemaNameRE = regexp.MustCompile(`^tenant_[0-9a-f]{8}_[0-9a-f]{4}_[0-9a-f]{4}_[0-9a-f]{4}_[0-9a-f]{12}$`)

// SchemaFor is the tenant schema of a project: tenant_<uuid with _>.
func SchemaFor(projectID string) string {
	return "tenant_" + strings.ReplaceAll(strings.ToLower(projectID), "-", "_")
}

// ident quotes one identifier.
func ident(name string) string { return pgx.Identifier{name}.Sanitize() }

// qualified quotes schema.name.
func qualified(schema, name string) string { return pgx.Identifier{schema, name}.Sanitize() }

// libpqEnv is the environment pg_dump / pg_restore connect with: the
// server, database, login and TLS settings of cfg (parsed from connString)
// and nothing else from the worker's environment besides PATH. Same rules
// as the compliance export's pg_dump (internal/compliance libpqEnv).
func libpqEnv(cfg *pgx.ConnConfig, connString, appName string) []string {
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"PGHOST=" + cfg.Host,
		"PGPORT=" + strconv.Itoa(int(cfg.Port)),
		"PGUSER=" + cfg.User,
		"PGDATABASE=" + cfg.Database,
		"PGAPPNAME=" + appName,
		"PGCONNECT_TIMEOUT=10",
		"PGPASSFILE=/dev/null",
	}
	if cfg.Password != "" {
		env = append(env, "PGPASSWORD="+cfg.Password)
	}
	params := connStringParams(connString)
	for _, k := range []string{"sslmode", "sslrootcert", "sslcert", "sslkey"} {
		v := params[k]
		if v == "" {
			v = os.Getenv("PG" + strings.ToUpper(k))
		}
		if v != "" {
			env = append(env, "PG"+strings.ToUpper(k)+"="+v)
		}
	}
	return env
}

// connStringParams returns the parameters of a postgres:// URL or a
// keyword=value connection string.
func connStringParams(s string) map[string]string {
	out := map[string]string{}
	if strings.HasPrefix(s, "postgres://") || strings.HasPrefix(s, "postgresql://") {
		u, err := url.Parse(s)
		if err != nil {
			return out
		}
		for k, v := range u.Query() {
			if len(v) > 0 {
				out[k] = v[0]
			}
		}
		return out
	}
	for _, field := range strings.Fields(s) {
		if k, v, ok := strings.Cut(field, "="); ok {
			out[k] = strings.Trim(v, `'`)
		}
	}
	return out
}

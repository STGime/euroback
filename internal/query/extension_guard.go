package query

import "fmt"

// extensionsManagedMsg explains why an extension statement is refused on
// the shared cluster: extensions belong to the whole database, not to one
// project's schema, so creating, changing or removing one affects every
// project on it.
const extensionsManagedMsg = "extensions are managed by the platform: they belong to the whole database, " +
	"not to your project, so they can't be created, changed or removed from project SQL. " +
	"On Pro, contact support and we enable the one you need for your project; on Team, install it over your database's direct connection"

// ValidateNoExtensionStatements refuses CREATE / ALTER / DROP EXTENSION and
// COMMENT ON EXTENSION. It is the lexical check for the unattended paths
// (cron) that can't run DO blocks or new routines; the console paths are
// covered at the database by the owner-rights guard's extension check,
// which also sees dynamic SQL. Mirrored in functions-runner/sql_guard.ts.
func ValidateNoExtensionStatements(sql string) error {
	stmts, err := splitPrivStatements(sql)
	if err != nil {
		return err
	}
	for _, st := range stmts {
		kw := func(i int) string {
			if i >= 0 && i < len(st) {
				return st[i].kw
			}
			return ""
		}
		switch kw(0) {
		case "create", "alter", "drop":
			if kw(1) == "extension" {
				return refused(fmt.Errorf("%s", extensionsManagedMsg))
			}
		case "comment":
			if kw(1) == "on" && kw(2) == "extension" {
				return refused(fmt.Errorf("%s", extensionsManagedMsg))
			}
		}
	}
	return nil
}

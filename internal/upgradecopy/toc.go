package upgradecopy

import (
	"regexp"
	"strings"
)

// bootstrapFunctions are the functions provisioning creates in every
// tenant schema, on the shared cluster and on a dedicated instance alike.
// The dedicated bootstrap has already created them, so the restore skips
// the dump's copies.
var bootstrapFunctions = []string{"auth_uid()", "auth_role()", "auth_email()"}

// tocEntryRE splits a `pg_restore -l` line: "<dump id>; <catalog oid>
// <oid> <rest>". Comment lines start with ';'.
var tocEntryRE = regexp.MustCompile(`^\d+; \d+ \d+ (.*)$`)

// filterTOC returns the restore list for the dump of schema: every entry
// except the schema itself (the bootstrap created it) and the bootstrap's
// functions. The system tables are already left out of the dump
// (pg_dump --exclude-table), with their indexes, policies and triggers.
//
// An entry's rest is "<TYPE> <namespace> <tag> <owner>"; the namespace of
// a SCHEMA entry is "-", its tag the schema name.
func filterTOC(list, schema string) (kept string, dropped []string) {
	var b strings.Builder
	for _, line := range strings.Split(list, "\n") {
		m := tocEntryRE.FindStringSubmatch(line)
		if m != nil && skipEntry(m[1], schema) {
			dropped = append(dropped, line)
			continue
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n") + "\n", dropped
}

func skipEntry(rest, schema string) bool {
	if rest == "SCHEMA - "+schema || strings.HasPrefix(rest, "SCHEMA - "+schema+" ") {
		return true
	}
	if strings.HasPrefix(rest, "COMMENT - SCHEMA "+schema+" ") || rest == "COMMENT - SCHEMA "+schema {
		return true
	}
	for _, f := range bootstrapFunctions {
		p := "FUNCTION " + schema + " " + f
		if rest == p || strings.HasPrefix(rest, p+" ") {
			return true
		}
	}
	return false
}

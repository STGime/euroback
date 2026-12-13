package workers

import (
	"context"
	"os"
	"testing"
)

// TestCopyRoles_DB: copyRoles creates the old instance's roles (not the
// owner, not pg_* / _rdb*) on the new one, NOLOGIN, once. Needs two
// PostgreSQL servers: RESTORE_ROLES_OLD_DSN / RESTORE_ROLES_NEW_DSN
// (owner logins); skipped otherwise.
func TestCopyRoles_DB(t *testing.T) {
	oldDSN, newDSN := os.Getenv("RESTORE_ROLES_OLD_DSN"), os.Getenv("RESTORE_ROLES_NEW_DSN")
	if oldDSN == "" || newDSN == "" {
		t.Skip("RESTORE_ROLES_OLD_DSN / RESTORE_ROLES_NEW_DSN not set")
	}
	ctx := context.Background()
	created, err := copyRoles(ctx, oldDSN, newDSN)
	if err != nil {
		t.Fatalf("copyRoles: %v", err)
	}
	t.Logf("created %v", created)
	for _, r := range created {
		if r == "eurobase_owner" || r == "_rdb_superadmin" || len(r) > 3 && r[:3] == "pg_" {
			t.Errorf("must not create %q", r)
		}
	}
	again, err := copyRoles(ctx, oldDSN, newDSN)
	if err != nil || len(again) != 0 {
		t.Errorf("second run: created %v, err %v; want none", again, err)
	}
}

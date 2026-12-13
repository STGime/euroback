package workers

import (
	"context"
	"log/slog"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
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
	created, err := copyRoles(ctx, oldDSN, newDSN, nil, slog.Default())
	if err != nil {
		t.Fatalf("copyRoles: %v", err)
	}
	t.Logf("created %v", created)
	for _, r := range created {
		if r == "eurobase_owner" || r == "_rdb_superadmin" || len(r) > 3 && r[:3] == "pg_" {
			t.Errorf("must not create %q", r)
		}
	}
	again, err := copyRoles(ctx, oldDSN, newDSN, nil, slog.Default())
	if err != nil || len(again) != 0 {
		t.Errorf("second run: created %v, err %v; want none", again, err)
	}
}

// With the old instance unreachable, copyRoles creates the fallback
// roles. Needs RESTORE_ROLES_NEW_DSN.
func TestCopyRoles_Fallback_DB(t *testing.T) {
	newDSN := os.Getenv("RESTORE_ROLES_NEW_DSN")
	if newDSN == "" {
		t.Skip("RESTORE_ROLES_NEW_DSN not set")
	}
	ctx := context.Background()
	role := "restore_fallback_probe_role"
	created, err := copyRoles(ctx, "postgres://x:y@127.0.0.1:1/none?connect_timeout=2", newDSN, []string{role}, slog.Default())
	if err != nil {
		t.Fatalf("copyRoles: %v", err)
	}
	if len(created) != 1 || created[0] != role {
		t.Errorf("created %v, want [%s]", created, role)
	}
	t.Cleanup(func() {
		if c, err := pgx.Connect(ctx, newDSN); err == nil {
			_, _ = c.Exec(ctx, "DROP ROLE IF EXISTS "+role)
			c.Close(ctx)
		}
	})
}

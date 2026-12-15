package tenantlogin_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/eurobase/euroback/internal/tenantlogin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestKeepersSkipMovedProjects: once a project runs on a database of its
// own (an upgrade, #685), its shared copy's logins stay closed — the
// function and DDL keepers leave the schema alone. Other tenants are
// still repaired. Same environment as TestDDLLoginIntegration.
func TestKeepersSkipMovedProjects(t *testing.T) {
	adminURL, devURL := os.Getenv("DDL_LOGIN_TEST_ADMIN_URL"), os.Getenv("DDL_LOGIN_TEST_DEV_URL")
	if adminURL == "" || devURL == "" {
		t.Skip("DDL_LOGIN_TEST_ADMIN_URL / DDL_LOGIN_TEST_DEV_URL not set")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, adminURL)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	dev, err := pgxpool.New(ctx, devURL)
	if err != nil {
		t.Fatal(err)
	}
	defer dev.Close()

	moved, movedSchema := provisionTestTenant(t, admin)
	_, stayedSchema := provisionTestTenant(t, admin)
	if _, err := admin.Exec(ctx, `INSERT INTO project_databases
		    (project_id, provider, provider_instance_id, host, port, database_name, username,
		     password_ciphertext, password_nonce, state)
		 VALUES ($1, 'scaleway', 'test-instance', 'db.invalid', 5432, 'rdb', 'owner', '\x00', '\x00', 'active')`, moved); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), `DELETE FROM project_databases WHERE project_id = $1`, moved)
	})

	roles := []string{
		tenantlogin.FuncRole(movedSchema), tenantlogin.DDLRole(movedSchema),
		tenantlogin.FuncRole(stayedSchema), tenantlogin.DDLRole(stayedSchema),
	}
	for _, r := range roles {
		if _, err := admin.Exec(ctx, "ALTER ROLE "+pgx.Identifier{r}.Sanitize()+" NOLOGIN"); err != nil {
			t.Fatal(err)
		}
	}

	database := dev.Config().ConnConfig.Database
	fe, err := tenantlogin.NewEnsurer(dev, database, []byte(strings.Repeat("f", 32)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fe.EnsureAll(ctx); err != nil {
		t.Logf("function keeper: %v", err) // other tenants in a shared test DB may fail; the roles below decide
	}
	de, err := tenantlogin.NewDDLEnsurer(dev, database, []byte(strings.Repeat("d", 32)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := de.EnsureAll(ctx); err != nil {
		t.Logf("ddl keeper: %v", err)
	}

	// The on-demand repair (a refused login, a migration) refuses too.
	if err := fe.EnsureOne(ctx, movedSchema); !errors.Is(err, tenantlogin.ErrSchemaMoved) {
		t.Errorf("function EnsureOne on a moved project = %v, want ErrSchemaMoved", err)
	}
	if err := de.EnsureOne(ctx, movedSchema); !errors.Is(err, tenantlogin.ErrSchemaMoved) {
		t.Errorf("DDL EnsureOne on a moved project = %v, want ErrSchemaMoved", err)
	}

	canLogin := func(role string) bool {
		var ok bool
		if err := admin.QueryRow(ctx, `SELECT rolcanlogin FROM pg_roles WHERE rolname = $1`, role).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	for i, r := range roles {
		want := i >= 2 // the moved project's two roles stay closed
		if got := canLogin(r); got != want {
			t.Errorf("%s LOGIN = %v, want %v", r, got, want)
		}
	}
}

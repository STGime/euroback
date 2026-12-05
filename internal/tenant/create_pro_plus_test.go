package tenant

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

// TestCreateProject_ProPlusPaid_DB: a paid Pro+ project (checkout → billing
// webhook) is created like a paid Team project — no schema on the shared
// cluster (its data lives on its own database), no beta window — without
// Team beta access.
func TestCreateProject_ProPlusPaid_DB(t *testing.T) {
	pool := setupTestDB(t)
	ctx := context.Background()
	svc := &TenantService{pool: pool}

	email := fmt.Sprintf("proplus-create-%d@test.eurobase.local", time.Now().UnixNano())
	uid := insertTestPlatformUser(t, pool, email)
	slug := fmt.Sprintf("test-pp-%d", time.Now().UnixNano())

	id, err := svc.CreateProjectForBilling(ctx, uid, email, "Pro Plus", slug, "fr-par", "pro_plus", nil, true)
	if err != nil {
		t.Fatalf("paid Pro+ project: %v", err)
	}
	t.Cleanup(func() { cleanupProject(t, pool, id) })

	var plan, schema string
	var betaEnds *time.Time
	if err := pool.QueryRow(ctx, `SELECT plan, schema_name, beta_ends_at FROM projects WHERE id = $1`, id).
		Scan(&plan, &schema, &betaEnds); err != nil {
		t.Fatal(err)
	}
	if plan != "pro_plus" || betaEnds != nil {
		t.Fatalf("project plan %q, beta_ends_at %v; want pro_plus, none", plan, betaEnds)
	}
	var schemaExists bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = $1)`, schema).Scan(&schemaExists); err != nil {
		t.Fatal(err)
	}
	if schemaExists {
		t.Fatalf("Pro+ project got a shared-cluster schema %s", schema)
	}

	// Without payment it is refused.
	if _, err := svc.CreateProject(ctx, uid, email, CreateProjectRequest{Name: "Free PP", Slug: slug + "-x", Region: "fr-par", Plan: "pro_plus"}); !errors.Is(err, ErrCheckoutRequired) {
		t.Fatalf("unpaid Pro+ project: err %v, want ErrCheckoutRequired", err)
	}
}

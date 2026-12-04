package tenant

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A project suspended because its subscription ended keeps only GET
// …/connection and …/connection/state; other suspensions keep nothing.
func TestSuspendedProjectRouteOpen_DB(t *testing.T) {
	pool := setupTestDB(t)
	ctx := context.Background()
	uid := insertTestPlatformUser(t, pool, fmt.Sprintf("susproute-%d@test.eurobase.local", time.Now().UnixNano()))

	mk := func(ended bool) string {
		slug := fmt.Sprintf("test-susp-%d", time.Now().UnixNano())
		var pid string
		if err := pool.QueryRow(ctx,
			`INSERT INTO projects (owner_id, name, slug, schema_name, s3_bucket, region, plan, status,
			                       billing_suspended_at, subscription_ended_at, data_delete_after)
			 VALUES ($1, 'S', $2, $3, $4, 'fr-par', 'team', 'suspended',
			         CASE WHEN $5 THEN now() END, CASE WHEN $5 THEN now() END,
			         CASE WHEN $5 THEN now() + interval '30 days' END) RETURNING id`,
			uid, slug, "tenant_"+strings.ReplaceAll(slug, "-", "_"), "eurobase-"+slug, ended).Scan(&pid); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM projects WHERE id = $1`, pid) })
		return pid
	}
	ended, admin := mk(true), mk(false)

	for _, tc := range []struct {
		pid, method, path string
		want              bool
	}{
		{ended, "GET", "/connection", true},
		{ended, "GET", "/connection/state", true},
		{ended, "POST", "/connection/rotate", false},
		{ended, "GET", "/connection/rotate", false},
		{ended, "GET", "/data/sql", false},
		{ended, "GET", "/connection/", false},
		{admin, "GET", "/connection", false},
	} {
		r := httptest.NewRequest(tc.method, "/platform/projects/"+tc.pid+tc.path, nil)
		if got := SuspendedProjectRouteOpen(ctx, pool, tc.pid, r); got != tc.want {
			t.Errorf("%s %s (ended=%v): got %v, want %v", tc.method, tc.path, tc.pid == ended, got, tc.want)
		}
	}
}

package tenant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The alert names the project and says whether it is paid for.
func TestTeamDatabaseFailedAlert_DB(t *testing.T) {
	pool := setupTestDB(t)
	ctx := context.Background()
	got := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var body struct {
			Embeds []map[string]any `json:"embeds"`
		}
		_ = json.Unmarshal(b, &body)
		if len(body.Embeds) == 1 {
			got <- fmt.Sprint(body.Embeds[0]["description"])
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	uid := insertTestPlatformUser(t, pool, fmt.Sprintf("dbfail-%d@test.eurobase.local", time.Now().UnixNano()))
	slug := fmt.Sprintf("test-dbfail-%d", time.Now().UnixNano())
	var pid string
	if err := pool.QueryRow(ctx,
		`INSERT INTO projects (owner_id, name, slug, schema_name, s3_bucket, region, plan, status)
		 VALUES ($1, 'Fail', $2, $3, $4, 'fr-par', 'team', 'active') RETURNING id`,
		uid, slug, "tenant_"+strings.ReplaceAll(slug, "-", "_"), "eurobase-"+slug).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM public.subscriptions WHERE project_id = $1`, pid)
		_, _ = pool.Exec(context.Background(), `DELETE FROM projects WHERE id = $1`, pid)
	})
	if _, err := pool.Exec(ctx,
		`INSERT INTO public.subscriptions (project_id, mollie_customer_id, mollie_subscription_id, plan, price_cents, currency, billing_interval, status, started_at)
		 VALUES ($1, 'cst_f', $2, 'team', 14900, 'EUR', '1 month', 'active', now())`, pid, "sub_"+slug); err != nil {
		t.Fatal(err)
	}

	TeamDatabaseFailedAlert(pool, srv.URL)(ctx, pid, errors.New("poll: provider reports failed state"))
	select {
	case d := <-got:
		if !strings.Contains(d, slug) || !strings.Contains(d, "Paid project") || !strings.Contains(d, "failed state") {
			t.Errorf("alert = %q, want slug, paid note and error", d)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no alert posted")
	}
}

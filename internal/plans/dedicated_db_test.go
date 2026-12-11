package plans

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// plan_limits.dedicated_db (CheckDedicatedDB: connection, backups, restore
// routes) names the same plans as IsDedicatedPlan (where the data lives).
// Pro+ (000177) must have its limits row, priced, with Pro's per-request
// limits.
func TestDedicatedPlans_MatchPlanLimits_DB(t *testing.T) {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Skipf("cannot connect: %v", err)
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		t.Skipf("cannot ping: %v", err)
	}

	rows, err := pool.Query(ctx, `SELECT plan FROM public.plan_limits WHERE dedicated_db ORDER BY plan`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			t.Fatal(err)
		}
		got = append(got, p)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := slices.Clone(dedicatedPlans)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("plan_limits.dedicated_db plans = %v, dedicatedPlans = %v", got, want)
	}

	svc := NewLimitsService(pool)
	pro, err := svc.GetLimits(ctx, "pro")
	if err != nil {
		t.Fatal(err)
	}
	pp, err := svc.GetLimits(ctx, "pro_plus")
	if err != nil {
		t.Fatal(err)
	}
	if pp.PriceCents == nil || *pp.PriceCents != 4900 {
		t.Errorf("pro_plus price_cents = %v, want 4900", pp.PriceCents)
	}
	if pp.RateLimitRPS != pro.RateLimitRPS || pp.UploadSizeMB != pro.UploadSizeMB ||
		pp.EdgeFunctionLimit != pro.EdgeFunctionLimit || pp.LogRetentionDays != pro.LogRetentionDays {
		t.Errorf("pro_plus request limits differ from pro: %+v vs %+v", pp, pro)
	}
	if pp.DBSizeMB != 25600 || pp.WSConnections != 25000 || pp.MAULimit != 250000 ||
		pp.BackupRetentionDays != 7 || pp.IncludedRestoresPerMonth != 1 || pp.ProjectLimit != 0 {
		t.Errorf("pro_plus limits = %+v", pp)
	}
}

// GET /platform/config/plans lists Pro+ only while it can be bought.
func TestHandleGetPlans_ProPlusBehindFlag_DB(t *testing.T) {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Skipf("cannot connect: %v", err)
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		t.Skipf("cannot ping: %v", err)
	}
	svc := NewLimitsService(pool)
	listed := func(open func(*http.Request) bool) []string {
		rec := httptest.NewRecorder()
		HandleGetPlans(svc, open)(rec, httptest.NewRequest(http.MethodGet, "/platform/config/plans", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		var got []PlanLimits
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, p := range got {
			names = append(names, p.Plan)
		}
		return names
	}
	for name, open := range map[string]func(*http.Request) bool{"nil": nil, "closed": func(*http.Request) bool { return false }} {
		if got := listed(open); slices.Contains(got, "pro_plus") || !slices.Contains(got, "pro") {
			t.Errorf("%s: plans = %v, want pro without pro_plus", name, got)
		}
	}
	if got := listed(func(*http.Request) bool { return true }); !slices.Contains(got, "pro_plus") {
		t.Errorf("open: plans = %v, want pro_plus listed", got)
	}
}

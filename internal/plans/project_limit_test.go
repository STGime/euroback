package plans

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Free projects are limited per account (whatever else it has); paid
// projects aren't; suspended projects don't count.
func TestCheckProjectLimit_DB(t *testing.T) {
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
	free, err := svc.GetLimits(ctx, "free")
	if err != nil || free.ProjectLimit < 1 {
		t.Fatalf("free limits: %+v %v", free, err)
	}

	email := fmt.Sprintf("projlimit-%d@test.eurobase.local", time.Now().UnixNano())
	var uid string
	if err := pool.QueryRow(ctx,
		`INSERT INTO platform_users (email, password_hash, email_confirmed_at) VALUES ($1, 'x', now()) RETURNING id::text`,
		email).Scan(&uid); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM projects WHERE owner_id = $1::uuid`, uid)
		_, _ = pool.Exec(context.Background(), `DELETE FROM platform_users WHERE id = $1::uuid`, uid)
	})
	add := func(plan, status string) {
		slug := fmt.Sprintf("test-projlimit-%d", time.Now().UnixNano())
		if _, err := pool.Exec(ctx,
			`INSERT INTO projects (owner_id, name, slug, schema_name, s3_bucket, region, plan, status)
			 VALUES ($1, 'L', $2, $3, $4, 'fr-par', $5, $6)`,
			uid, slug, "tenant_"+strings.ReplaceAll(slug, "-", "_"), "eurobase-"+slug, plan, status); err != nil {
			t.Fatal(err)
		}
	}

	// Without a paid project: the Free limit.
	for i := 0; i < free.ProjectLimit; i++ {
		if err := svc.CheckProjectLimit(ctx, uid, "free", false); err != nil {
			t.Fatalf("free project %d of %d refused: %v", i+1, free.ProjectLimit, err)
		}
		add("free", "active")
	}
	if err := svc.CheckProjectLimit(ctx, uid, "free", false); !errors.Is(err, ErrFreeProjectLimit) {
		t.Fatalf("free project over the limit: err = %v, want ErrFreeProjectLimit", err)
	}
	// Paid projects are always possible.
	for _, tc := range []struct {
		plan string
		paid bool
	}{{"pro", false}, {"pro", true}, {"team", true}, {"legal_team", true}, {"team", false}} {
		if err := svc.CheckProjectLimit(ctx, uid, tc.plan, tc.paid); err != nil {
			t.Errorf("%s (paid=%v) refused: %v", tc.plan, tc.paid, err)
		}
	}

	// A free beta Team project doesn't make the account a paying one.
	add("team", "active")
	if _, err := pool.Exec(ctx,
		`UPDATE projects SET beta_ends_at = now() + interval '14 days' WHERE owner_id = $1::uuid AND plan = 'team'`, uid); err != nil {
		t.Fatal(err)
	}
	if err := svc.CheckProjectLimit(ctx, uid, "free", false); !errors.Is(err, ErrFreeProjectLimit) {
		t.Fatalf("with only a beta Team project: err = %v, want ErrFreeProjectLimit", err)
	}

	// With a project that is paid for (here comped): up to
	// FreeProjectsWithPaidPlan Free projects, and any number of paid ones.
	for i := 0; i < 12; i++ {
		add("pro", "active")
	}
	if _, err := pool.Exec(ctx,
		`UPDATE projects SET comped_until = now() + interval '30 days'
		  WHERE id = (SELECT id FROM projects WHERE owner_id = $1::uuid AND plan = 'pro' LIMIT 1)`, uid); err != nil {
		t.Fatal(err)
	}
	for i := free.ProjectLimit; i < FreeProjectsWithPaidPlan; i++ {
		if err := svc.CheckProjectLimit(ctx, uid, "free", false); err != nil {
			t.Fatalf("paying account, free project %d refused: %v", i+1, err)
		}
		add("free", "active")
	}
	if err := svc.CheckProjectLimit(ctx, uid, "free", false); !errors.Is(err, ErrFreeProjectLimit) {
		t.Fatalf("paying account over %d Free projects: err = %v, want ErrFreeProjectLimit", FreeProjectsWithPaidPlan, err)
	}
	if err := svc.CheckProjectLimit(ctx, uid, "pro", true); err != nil {
		t.Errorf("pro with 13 pro + 10 free refused: %v", err)
	}

	// The account stops paying: its Free projects stay, new ones wait
	// until it is under the Free limit. Suspended projects don't count.
	if _, err := pool.Exec(ctx, `UPDATE projects SET status = 'suspended' WHERE owner_id = $1::uuid AND plan = 'pro'`, uid); err != nil {
		t.Fatal(err)
	}
	if err := svc.CheckProjectLimit(ctx, uid, "free", false); !errors.Is(err, ErrFreeProjectLimit) {
		t.Fatalf("after the paid projects ended: err = %v, want ErrFreeProjectLimit", err)
	}
	var kept int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM projects WHERE owner_id = $1::uuid AND plan = 'free' AND status = 'active'`, uid).Scan(&kept)
	if kept != FreeProjectsWithPaidPlan {
		t.Errorf("free projects kept = %d, want %d", kept, FreeProjectsWithPaidPlan)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE projects SET status = 'suspended' WHERE id IN (SELECT id FROM projects WHERE owner_id = $1::uuid AND plan = 'free' AND status = 'active' LIMIT $2)`,
		uid, FreeProjectsWithPaidPlan-free.ProjectLimit+1); err != nil {
		t.Fatal(err)
	}
	if err := svc.CheckProjectLimit(ctx, uid, "free", false); err != nil {
		t.Errorf("free project once under the Free limit again: %v", err)
	}
}
